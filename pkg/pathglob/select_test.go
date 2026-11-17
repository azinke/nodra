package pathglob

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSelectExpandsDirectoriesAndAppliesExcludes(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"out/app", "out/debug.log", "out/sub/lib", "skip/out", "top.txt"} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "top.txt"), filepath.Join(root, "out", "link")); err != nil {
		t.Fatal(err)
	}
	files, err := Select(context.Background(), root, []string{"out/", "*.txt"}, []string{"**/*.log", "out/sub/**"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"out/app", "top.txt"}; !slices.Equal(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
	// Like GitLab, excluding a directory does not exclude its files.
	files, err = Select(context.Background(), root, []string{"out/"}, []string{"out/sub"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"out/app", "out/debug.log", "out/sub/lib"}; !slices.Equal(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
	if _, err := Select(context.Background(), root, []string{"**"}, nil, 2); !errors.Is(err, ErrTooManyFiles) {
		t.Fatalf("limit error = %v", err)
	}
}

func TestSelectSkipsUnreachableDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable directories")
	}
	root := t.TempDir()
	for _, name := range []string{"build/out/app", "build/tmp/x", "private/secret"} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	private := filepath.Join(root, "private")
	if err := os.Chmod(private, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(private, 0o755) })
	files, err := Select(context.Background(), root, []string{"build/*/app", "{build,dist}/out/**"}, nil, 10)
	if err != nil {
		t.Fatalf("visited a directory no pattern can match: %v", err)
	}
	if want := []string{"build/out/app"}; !slices.Equal(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
}
