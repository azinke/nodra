//go:build linux

package artifact

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/azinke/nodra/pkg/fsroot"
	"golang.org/x/sys/unix"
)

// Workspace pins a workspace directory for a sequence of captures. Value
// copies share a close lifetime. Close waits for in-flight copies. Producers
// must stop writing before capture.
type Workspace struct{ state *workspaceState }

type workspaceState struct {
	mu     sync.RWMutex
	rootFD int
	device uint64
	ready  bool
	closed bool
}

// OpenWorkspace opens and pins the workspace without following symlinks.
func OpenWorkspace(ctx context.Context, workspace string) (*Workspace, error) {
	if ctx == nil || workspace == "" {
		return nil, errors.New("artifact workspace requires context and path")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rootFD, err := openDirectory(workspace)
	if err != nil {
		return nil, fmt.Errorf("open artifact workspace: %w", err)
	}
	var root unix.Stat_t
	if err := unix.Fstat(rootFD, &root); err != nil {
		return nil, errors.Join(err, unix.Close(rootFD))
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, unix.Close(rootFD))
	}
	return &Workspace{state: &workspaceState{rootFD: rootFD, device: uint64(root.Dev), ready: true}}, nil
}

// Close releases the pinned root; it is safe to call repeatedly.
func (workspace *Workspace) Close() error {
	if workspace == nil || workspace.state == nil {
		return nil
	}
	state := workspace.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.ready || state.closed {
		return nil
	}
	state.closed = true
	return unix.Close(state.rootFD)
}

// CopyWorkspaceFile streams a single quiescent workspace file.
func CopyWorkspaceFile(ctx context.Context, workspace, name string, destination io.Writer, limit int64) (size int64, digest [32]byte, resultErr error) {
	root, err := OpenWorkspace(ctx, workspace)
	if err != nil {
		return 0, digest, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	return root.CopyFile(ctx, name, destination, limit)
}

// CopyFile streams from the pinned root. limit is the remaining byte budget,
// capped at MaxFileBytes. Discard destination on any error.
func (workspace *Workspace) CopyFile(ctx context.Context, name string, destination io.Writer, limit int64) (int64, [32]byte, error) {
	size, digest, _, err := workspace.capture(ctx, name, destination, limit)
	return size, digest, err
}

// readLink returns the target of name when it is a symbolic link, and false
// for any other entry. It never follows a link.
func (workspace *Workspace) readLink(name string) (target string, link bool, resultErr error) {
	if err := validatePath(name); err != nil {
		return "", false, err
	}
	state := workspace.state
	state.mu.RLock()
	defer state.mu.RUnlock()
	if !state.ready || state.closed {
		return "", false, errors.New("artifact workspace is closed")
	}
	fd, err := openArtifactPath(state.rootFD, name, unix.O_NOFOLLOW)
	if err != nil {
		return "", false, err
	}
	defer func() { resultErr = errors.Join(resultErr, unix.Close(fd)) }()
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return "", false, err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFLNK {
		return "", false, nil
	}
	buffer := make([]byte, fsroot.MaxLinkBytes+1)
	n, err := unix.Readlinkat(fd, "", buffer)
	if err != nil {
		return "", false, fmt.Errorf("read artifact link %q: %w", name, err)
	}
	return string(buffer[:n]), true, nil
}

// capture is CopyFile that also reports whether any execute bit is set.
func (workspace *Workspace) capture(ctx context.Context, name string, destination io.Writer, limit int64) (size int64, digest [32]byte, executable bool, resultErr error) {
	if ctx == nil || destination == nil || workspace == nil || workspace.state == nil {
		return 0, digest, false, errors.New("artifact copy requires context, workspace, and destination")
	}
	if limit < 0 || limit > MaxFileBytes {
		return 0, digest, false, errors.New("invalid artifact byte limit")
	}
	if err := ctx.Err(); err != nil {
		return 0, digest, false, err
	}
	if err := validatePath(name); err != nil {
		return 0, digest, false, err
	}

	state := workspace.state
	state.mu.RLock()
	defer state.mu.RUnlock()
	if !state.ready || state.closed {
		return 0, digest, false, errors.New("artifact workspace is closed")
	}
	fd, err := openArtifact(state.rootFD, name)
	if err != nil {
		return 0, digest, false, err
	}
	source := os.NewFile(uintptr(fd), name)
	defer func() { resultErr = errors.Join(resultErr, source.Close()) }()

	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		return 0, digest, false, err
	}
	if before.Mode&unix.S_IFMT != unix.S_IFREG || before.Nlink != 1 || uint64(before.Dev) != state.device {
		return 0, digest, false, fmt.Errorf("artifact %q must be a single-link regular file on the workspace filesystem", name)
	}
	if before.Size < 0 {
		return 0, digest, false, fmt.Errorf("invalid artifact size at %q", name)
	}
	if before.Size > limit {
		return 0, digest, false, fmt.Errorf("%w at %q", ErrLimit, name)
	}

	hash := sha256.New()
	count, err := copyBounded(ctx, io.MultiWriter(destination, hash), source, limit)
	if err != nil {
		return 0, digest, false, err
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil {
		return 0, digest, false, err
	}
	if count != before.Size || after.Size != before.Size || after.Mtim != before.Mtim ||
		after.Ctim != before.Ctim || after.Nlink != 1 || after.Mode&unix.S_IFMT != unix.S_IFREG ||
		after.Dev != before.Dev || after.Ino != before.Ino {
		return 0, digest, false, fmt.Errorf("artifact %q changed while being captured", name)
	}
	if err := ctx.Err(); err != nil {
		return 0, digest, false, err
	}
	copy(digest[:], hash.Sum(nil))
	return count, digest, before.Mode&0o111 != 0, nil
}
