//go:build windows

package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/sys/windows"
)

func windowsWorkspace(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp(".", ".artifact-workspace-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("remove workspace: %v", err)
		}
	})
	return root
}

func TestWindowsCopyWorkspaceFile(t *testing.T) {
	root := windowsWorkspace(t)
	if err := os.Mkdir(filepath.Join(root, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("payload"), 8192)
	if err := os.WriteFile(filepath.Join(root, "dir", "file"), data, 0600); err != nil {
		t.Fatal(err)
	}
	var result bytes.Buffer
	size, digest, err := CopyWorkspaceFile(context.Background(), root, "dir/file", &result, int64(len(data)))
	if err != nil || size != int64(len(data)) || digest != sha256.Sum256(data) || !bytes.Equal(result.Bytes(), data) {
		t.Fatalf("copy: size=%d digest=%x bytes=%d error=%v", size, digest, result.Len(), err)
	}
	result.Reset()
	if _, _, err := CopyWorkspaceFile(context.Background(), root, "dir/file", &result, int64(len(data)-1)); err == nil || result.Len() != 0 {
		t.Fatalf("over budget: wrote %d bytes, error=%v", result.Len(), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := CopyWorkspaceFile(ctx, root, "dir/file", io.Discard, MaxFileBytes); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled copy: %v", err)
	}
}

func TestWindowsCopyRejectsHardlinksAndSymlinks(t *testing.T) {
	root := windowsWorkspace(t)
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(file, filepath.Join(root, "hardlink")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../file", "file", "hardlink"} {
		if _, _, err := CopyWorkspaceFile(context.Background(), root, name, io.Discard, MaxFileBytes); err == nil {
			t.Errorf("accepted unsafe source %q", name)
		}
	}
	if err := os.Symlink(file, filepath.Join(root, "link")); err != nil {
		t.Logf("symlink creation unavailable: %v", err)
		return
	}
	if _, _, err := CopyWorkspaceFile(context.Background(), root, "link", io.Discard, MaxFileBytes); err == nil {
		t.Fatal("accepted a symlink")
	}
	if err := os.Symlink(root, filepath.Join(root, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := CopyWorkspaceFile(context.Background(), root, "dirlink/file", io.Discard, MaxFileBytes); err == nil {
		t.Fatal("accepted a directory symlink")
	}
}

func TestWindowsCopyRejectsOpenWriter(t *testing.T) {
	root := windowsWorkspace(t)
	name := filepath.Join(root, "file")
	if err := os.WriteFile(name, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	writer, err := os.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _, captureErr := CopyWorkspaceFile(context.Background(), root, "file", io.Discard, MaxFileBytes)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if captureErr == nil {
		t.Fatal("accepted a file with an open writer")
	}
	if _, _, err := CopyWorkspaceFile(context.Background(), root, "file", io.Discard, MaxFileBytes); err != nil {
		t.Fatalf("capture after writer close: %v", err)
	}
}

func TestWindowsCopyAllowsWritableDirectoryHandle(t *testing.T) {
	root := windowsWorkspace(t)
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	path, err := windows.UTF16PtrFromString(root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(path, windows.FILE_WRITE_DATA,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	if _, _, err := CopyWorkspaceFile(context.Background(), root, "file", io.Discard, MaxFileBytes); err != nil {
		t.Fatalf("capture with writable directory handle: %v", err)
	}
}

type windowsRenameWriter struct {
	oldName, newName string
	renameErr        error
}

func (writer *windowsRenameWriter) Write(data []byte) (int, error) {
	writer.renameErr = os.Rename(writer.oldName, writer.newName)
	return len(data), nil
}

func TestWindowsCopyPinsParentDirectories(t *testing.T) {
	root := windowsWorkspace(t)
	dir := filepath.Join(root, "dir")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	destination := &windowsRenameWriter{oldName: dir, newName: filepath.Join(root, "moved")}
	if _, _, err := CopyWorkspaceFile(context.Background(), root, "dir/file", destination, MaxFileBytes); err != nil {
		t.Fatal(err)
	}
	if destination.renameErr == nil {
		t.Fatal("parent directory was renamed during capture")
	}
}

func TestWindowsConcurrentCopies(t *testing.T) {
	root := windowsWorkspace(t)
	data := bytes.Repeat([]byte("concurrent"), 8192)
	if err := os.WriteFile(filepath.Join(root, "file"), data, 0600); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for range 4 {
		group.Add(1)
		go func() {
			defer group.Done()
			var result bytes.Buffer
			_, _, err := CopyWorkspaceFile(context.Background(), root, "file", &result, MaxFileBytes)
			if err != nil || !bytes.Equal(result.Bytes(), data) {
				t.Errorf("concurrent copy: bytes=%d error=%v", result.Len(), err)
			}
		}()
	}
	group.Wait()
}

func TestWindowsWorkspacePinsRootAcrossCopies(t *testing.T) {
	parent := windowsWorkspace(t)
	root := filepath.Join(parent, "workspace")
	moved := filepath.Join(parent, "moved")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	workspace, err := OpenWorkspace(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	if _, _, err := workspace.CopyFile(context.Background(), "file", io.Discard, MaxFileBytes); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, moved); err == nil {
		t.Fatal("renamed pinned workspace")
	}
	if _, _, err := workspace.CopyFile(context.Background(), "file", io.Discard, MaxFileBytes); err != nil {
		t.Fatal(err)
	}
	copiedWorkspace := *workspace
	if err := copiedWorkspace.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := workspace.CopyFile(context.Background(), "file", io.Discard, MaxFileBytes); err == nil {
		t.Fatal("copy after close succeeded")
	}
	if err := os.Rename(root, moved); err != nil {
		t.Fatalf("workspace remains pinned after close: %v", err)
	}
	if err := (&Workspace{}).Close(); err != nil {
		t.Fatalf("zero workspace close: %v", err)
	}
}
