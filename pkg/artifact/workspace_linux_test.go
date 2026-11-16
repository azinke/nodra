//go:build linux

package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func testDirectory(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

func TestCopyWorkspaceFile(t *testing.T) {
	root := testDirectory(t)
	if err := os.Mkdir(filepath.Join(root, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("payload"), 8192)
	if err := os.WriteFile(filepath.Join(root, "dir", "file"), data, 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	size, digest, err := CopyWorkspaceFile(context.Background(), root, "dir/file", &out, int64(len(data)))
	if err != nil || size != int64(len(data)) || digest != sha256.Sum256(data) || !bytes.Equal(out.Bytes(), data) {
		t.Fatalf("copy: size=%d digest=%x bytes=%d error=%v", size, digest, out.Len(), err)
	}
	out.Reset()
	if _, _, err := CopyWorkspaceFile(context.Background(), root, "dir/file", &out, int64(len(data)-1)); err == nil || out.Len() != 0 {
		t.Fatalf("over budget: wrote %d bytes, error=%v", out.Len(), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := CopyWorkspaceFile(ctx, root, "dir/file", io.Discard, MaxFileBytes); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled copy: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "empty"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	size, digest, err = CopyWorkspaceFile(context.Background(), root, "empty", io.Discard, 0)
	if err != nil || size != 0 || digest != sha256.Sum256(nil) {
		t.Fatalf("empty copy: size=%d digest=%x error=%v", size, digest, err)
	}
	for _, limit := range []int64{-1, MaxFileBytes + 1} {
		if _, _, err := CopyWorkspaceFile(context.Background(), root, "empty", io.Discard, limit); err == nil {
			t.Errorf("accepted invalid limit %d", limit)
		}
	}
}

func TestCopyWorkspaceFileRejectsUnsafeSources(t *testing.T) {
	root := testDirectory(t)
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "file"), filepath.Join(root, "hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".", filepath.Join(root, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../file", "link", "dirlink/file", "file", "hardlink", "pipe"} {
		if _, _, err := CopyWorkspaceFile(context.Background(), root, name, io.Discard, MaxFileBytes); err == nil {
			t.Errorf("accepted unsafe source %q", name)
		}
	}
}

type mutateDestination struct {
	path string
}

func (destination mutateDestination) Write(data []byte) (int, error) {
	if err := os.WriteFile(destination.path, []byte("changed"), 0600); err != nil {
		return 0, err
	}
	return len(data), nil
}

func TestCopyWorkspaceFileDetectsMutation(t *testing.T) {
	root := testDirectory(t)
	name := filepath.Join(root, "file")
	if err := os.WriteFile(name, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := CopyWorkspaceFile(context.Background(), root, "file", mutateDestination{name}, MaxFileBytes); err == nil {
		t.Fatal("accepted a file modified during streaming")
	}
}

func TestWorkspacePinsRootAcrossCopies(t *testing.T) {
	parent := testDirectory(t)
	root := filepath.Join(parent, "workspace")
	replacement := filepath.Join(parent, "replacement")
	for _, dir := range []string{root, replacement} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(root, "first"), []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "second"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replacement, "second"), []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	workspace, err := OpenWorkspace(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	if _, _, err := workspace.CopyFile(context.Background(), "first", io.Discard, MaxFileBytes); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, filepath.Join(parent, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, root); err != nil {
		t.Fatal(err)
	}
	var result bytes.Buffer
	if _, _, err := workspace.CopyFile(context.Background(), "second", &result, MaxFileBytes); err != nil || result.String() != "original" {
		t.Fatalf("pinned root copy = %q, %v", result.String(), err)
	}
	copiedWorkspace := *workspace
	if err := copiedWorkspace.Close(); err != nil {
		t.Fatal(err)
	}
	if err := workspace.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := workspace.CopyFile(context.Background(), "second", io.Discard, MaxFileBytes); err == nil {
		t.Fatal("copy after close succeeded")
	}
	if err := (&Workspace{}).Close(); err != nil {
		t.Fatalf("zero workspace close: %v", err)
	}
}

type blockingWorkspaceWriter struct {
	started chan struct{}
	release chan struct{}
}

func (writer *blockingWorkspaceWriter) Write(data []byte) (int, error) {
	close(writer.started)
	<-writer.release
	return len(data), nil
}

func TestWorkspaceCloseWaitsForCopy(t *testing.T) {
	root := testDirectory(t)
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	workspace, err := OpenWorkspace(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	writer := &blockingWorkspaceWriter{started: make(chan struct{}), release: make(chan struct{})}
	copied := make(chan error, 1)
	go func() {
		_, _, err := workspace.CopyFile(context.Background(), "file", writer, MaxFileBytes)
		copied <- err
	}()
	select {
	case <-writer.started:
	case err := <-copied:
		t.Fatalf("copy ended before writing: %v", err)
	}
	closed := make(chan error, 1)
	go func() { closed <- workspace.Close() }()
	select {
	case err := <-closed:
		close(writer.release)
		<-copied
		t.Fatalf("close returned during copy: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(writer.release)
	if err := <-copied; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}
