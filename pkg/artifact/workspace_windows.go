//go:build windows

package artifact

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Workspace pins a workspace directory for a sequence of captures. Value
// copies share a close lifetime. Close waits for in-flight copies. Producers
// must stop writing before capture.
type Workspace struct{ state *workspaceState }

type workspaceState struct {
	mu      sync.RWMutex
	path    string
	handles []windows.Handle
	volume  uint32
	closed  bool
}

// OpenWorkspace opens and pins the workspace without following reparse points.
func OpenWorkspace(ctx context.Context, workspace string) (result *Workspace, resultErr error) {
	if ctx == nil || workspace == "" {
		return nil, errors.New("artifact workspace requires context and path")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absolute, err := filepath.Abs(workspace)
	if err != nil {
		return nil, err
	}
	volume := filepath.VolumeName(absolute)
	if len(volume) != 2 || volume[1] != ':' || !((volume[0] >= 'a' && volume[0] <= 'z') || (volume[0] >= 'A' && volume[0] <= 'Z')) {
		return nil, errors.New("artifact workspace requires a local drive-letter volume")
	}
	rootName, err := windows.UTF16PtrFromString(volume + `\`)
	if err != nil {
		return nil, err
	}
	if windows.GetDriveType(rootName) != windows.DRIVE_FIXED {
		return nil, errors.New("artifact workspace requires a fixed local NTFS volume")
	}
	root, err := windows.CreateFile(rootName, windows.FILE_LIST_DIRECTORY|windows.FILE_TRAVERSE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, fmt.Errorf("open artifact volume root: %w", err)
	}
	// Keep every ancestor open without delete sharing, so it cannot be moved
	// between relative opens. Attribute-only access does not enforce sharing.
	handles := []windows.Handle{root}
	defer func() {
		if resultErr != nil {
			for i := len(handles) - 1; i >= 0; i-- {
				resultErr = errors.Join(resultErr, windows.CloseHandle(handles[i]))
			}
		}
	}()
	if err := checkWindowsVolume(root); err != nil {
		return nil, err
	}
	rootInfo, err := windowsFileInfo(root, true)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimPrefix(absolute[len(volume):], `\`), `\`)
	current := root
	for _, part := range parts {
		if part == "" {
			continue
		}
		if part == "." || part == ".." || strings.ContainsAny(part, `\/:`) {
			return nil, fmt.Errorf("invalid artifact workspace component %q", part)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next, err := openWindowsComponent(current, part, true)
		if err != nil {
			return nil, fmt.Errorf("open artifact component %q: %w", part, err)
		}
		handles = append(handles, next)
		info, err := windowsFileInfo(next, true)
		if err != nil {
			return nil, fmt.Errorf("validate artifact component %q: %w", part, err)
		}
		if info.VolumeSerialNumber != rootInfo.VolumeSerialNumber {
			return nil, errors.New("artifact workspace crosses a volume boundary")
		}
		current = next
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &Workspace{state: &workspaceState{path: absolute, handles: handles, volume: rootInfo.VolumeSerialNumber}}, nil
}

// Close releases the pinned root; it is safe to call repeatedly.
func (workspace *Workspace) Close() error {
	if workspace == nil || workspace.state == nil {
		return nil
	}
	state := workspace.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.closed {
		return nil
	}
	state.closed = true
	var result error
	for i := len(state.handles) - 1; i >= 0; i-- {
		result = errors.Join(result, windows.CloseHandle(state.handles[i]))
	}
	state.handles = nil
	return result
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

// readLink returns the slash-separated target of name when it is a symbolic
// link, and false for any other entry. It never follows a link.
func (workspace *Workspace) readLink(name string) (target string, link bool, resultErr error) {
	if err := validatePath(name); err != nil {
		return "", false, err
	}
	state := workspace.state
	state.mu.RLock()
	defer state.mu.RUnlock()
	if state.closed || len(state.handles) == 0 {
		return "", false, errors.New("artifact workspace is closed")
	}
	// The pinned handles keep the workspace path from being moved.
	root, err := os.OpenRoot(state.path)
	if err != nil {
		return "", false, fmt.Errorf("open artifact workspace: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		info, err := root.Lstat(filepath.FromSlash(parent))
		if err != nil {
			return "", false, fmt.Errorf("validate artifact component %q: %w", parent, err)
		}
		if !info.IsDir() {
			return "", false, fmt.Errorf("artifact component %q is not a directory", parent)
		}
	}
	info, err := root.Lstat(filepath.FromSlash(name))
	if err != nil {
		return "", false, fmt.Errorf("validate artifact %q: %w", name, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return "", false, nil
	}
	target, err = root.Readlink(filepath.FromSlash(name))
	if err != nil {
		return "", false, fmt.Errorf("read artifact link %q: %w", name, err)
	}
	return filepath.ToSlash(target), true, nil
}

// capture is CopyFile that reports executable status. Windows has no execute
// permission bit, so captured files are never marked executable.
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
	if state.closed || len(state.handles) == 0 {
		return 0, digest, false, errors.New("artifact workspace is closed")
	}
	current := state.handles[len(state.handles)-1]
	var handles []windows.Handle
	defer func() {
		for i := len(handles) - 1; i >= 0; i-- {
			resultErr = errors.Join(resultErr, windows.CloseHandle(handles[i]))
		}
	}()
	parts := strings.Split(name, "/")
	for i, part := range parts {
		if err := ctx.Err(); err != nil {
			return 0, digest, false, err
		}
		directory := i != len(parts)-1
		next, err := openWindowsComponent(current, part, directory)
		if err != nil {
			return 0, digest, false, fmt.Errorf("open artifact component %q: %w", part, err)
		}
		handles = append(handles, next)
		info, err := windowsFileInfo(next, directory)
		if err != nil {
			return 0, digest, false, fmt.Errorf("validate artifact component %q: %w", part, err)
		}
		if info.VolumeSerialNumber != state.volume {
			return 0, digest, false, errors.New("artifact workspace crosses a volume boundary")
		}
		current = next
	}

	before, err := windowsFileInfo(current, false)
	if err != nil {
		return 0, digest, false, err
	}
	beforeBasic, err := windowsBasicFileInfo(current)
	if err != nil {
		return 0, digest, false, err
	}
	fileSize := uint64(before.FileSizeHigh)<<32 | uint64(before.FileSizeLow)
	if fileSize > uint64(limit) {
		return 0, digest, false, fmt.Errorf("%w at %q", ErrLimit, name)
	}
	// Transfer ownership of the leaf handle to os.File; its Read uses the
	// synchronous handle opened above.
	handles = handles[:len(handles)-1]
	source := os.NewFile(uintptr(current), name)
	defer func() { resultErr = errors.Join(resultErr, source.Close()) }()
	hash := sha256.New()
	count, err := copyBounded(ctx, io.MultiWriter(destination, hash), source, limit)
	if err != nil {
		return 0, digest, false, err
	}
	after, err := windowsFileInfo(current, false)
	if err != nil {
		return 0, digest, false, err
	}
	afterBasic, err := windowsBasicFileInfo(current)
	if err != nil {
		return 0, digest, false, err
	}
	if uint64(count) != fileSize || before.FileSizeHigh != after.FileSizeHigh ||
		before.FileSizeLow != after.FileSizeLow || before.LastWriteTime != after.LastWriteTime ||
		before.CreationTime != after.CreationTime || before.FileIndexHigh != after.FileIndexHigh ||
		before.FileIndexLow != after.FileIndexLow || before.VolumeSerialNumber != after.VolumeSerialNumber ||
		beforeBasic.ChangeTime != afterBasic.ChangeTime {
		return 0, digest, false, fmt.Errorf("artifact %q changed while being captured", name)
	}
	if err := ctx.Err(); err != nil {
		return 0, digest, false, err
	}
	copy(digest[:], hash.Sum(nil))
	return count, digest, false, nil
}

func checkWindowsVolume(root windows.Handle) error {
	var fs [32]uint16
	if err := windows.GetVolumeInformationByHandle(root, nil, 0, nil, nil, nil, &fs[0], uint32(len(fs))); err != nil {
		return fmt.Errorf("inspect artifact filesystem: %w", err)
	}
	if windows.UTF16ToString(fs[:]) != "NTFS" {
		return errors.New("artifact workspace requires NTFS")
	}
	var path [128]uint16
	const volumeNameGUID = 1
	n, err := windows.GetFinalPathNameByHandle(root, &path[0], uint32(len(path)), volumeNameGUID)
	if err != nil || n >= uint32(len(path)) {
		return errors.Join(errors.New("cannot verify artifact volume root"), err)
	}
	final := windows.UTF16ToString(path[:n])
	if !strings.HasPrefix(final, `\\?\Volume{`) || !strings.HasSuffix(final, `}\`) ||
		strings.ContainsAny(strings.TrimSuffix(strings.TrimPrefix(final, `\\?\Volume{`), `}\`), `\/`) {
		return errors.New("artifact drive does not resolve to a volume root")
	}
	return nil
}

func openWindowsComponent(parent windows.Handle, name string, directory bool) (windows.Handle, error) {
	objectName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	attributes := windows.OBJECT_ATTRIBUTES{
		RootDirectory: parent,
		ObjectName:    objectName,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	access := uint32(windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE)
	options := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if directory {
		access |= windows.FILE_LIST_DIRECTORY | windows.FILE_TRAVERSE
		options |= windows.FILE_DIRECTORY_FILE
	} else {
		access |= windows.FILE_READ_DATA
		options |= windows.FILE_NON_DIRECTORY_FILE
	}
	var handle windows.Handle
	var status windows.IO_STATUS_BLOCK
	sharing := uint32(windows.FILE_SHARE_READ)
	if directory {
		sharing |= windows.FILE_SHARE_WRITE
	}
	err = windows.NtCreateFile(&handle, access, &attributes, &status, nil, 0,
		sharing, windows.FILE_OPEN, options, 0, 0)
	return handle, err
}

type windowsBasicInfo struct {
	CreationTime   int64
	LastAccessTime int64
	LastWriteTime  int64
	ChangeTime     int64
	FileAttributes uint32
	_              uint32
}

func windowsBasicFileInfo(handle windows.Handle) (windowsBasicInfo, error) {
	var info windowsBasicInfo
	err := windows.GetFileInformationByHandleEx(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	return info, err
}

func windowsFileInfo(handle windows.Handle, directory bool) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return info, err
	}
	fileType, err := windows.GetFileType(handle)
	if err != nil {
		return info, err
	}
	if fileType != windows.FILE_TYPE_DISK || info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DEVICE) != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory || !directory && info.NumberOfLinks != 1 {
		return info, errors.New("artifact must be a non-reparse directory or a single-link regular disk file")
	}
	return info, nil
}
