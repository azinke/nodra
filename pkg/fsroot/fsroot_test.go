package fsroot_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/azinke/nodra/pkg/fsroot"
)

func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer root.Close()
	content := func(text string) func(io.Writer) error {
		return func(w io.Writer) error { _, err := io.WriteString(w, text); return err }
	}
	if err := fsroot.WriteFile(root, "a/b/c", 0o644, content("one")); err != nil {
		t.Fatal(err)
	}
	if err := fsroot.WriteFile(root, "a/b/c", 0o644, content("two")); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "a", "b", "c")); err != nil || string(data) != "two" {
		t.Fatalf("replaced file = %q, %v", data, err)
	}
	failure := errors.New("copy failed")
	if err := fsroot.WriteFile(root, "a/b/c", 0o644, func(io.Writer) error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("write error = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "a", "b", "c")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial file kept: %v", err)
	}
	for _, name := range []string{"a/b", "", ".", "../x", "/x", "a//b", "a/./b", `a\b`} {
		if err := fsroot.WriteFile(root, name, 0o644, content("x")); err == nil {
			t.Fatalf("WriteFile(%q) succeeded", name)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "b", "c"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fsroot.WriteFile(root, "a/b/c/d", 0o644, content("x")); err == nil {
		t.Fatal("created a directory over a file")
	}
}

func TestCreateFileDoesNotReplaceExistingEntries(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	write := func(w io.Writer) error {
		_, err := io.WriteString(w, "original")
		return err
	}
	if err := fsroot.CreateFile(root, "a/file", 0o644, write); err != nil {
		t.Fatal(err)
	}
	if err := fsroot.CreateFile(root, "a/file", 0o644, func(io.Writer) error {
		t.Fatal("writer called for an existing destination")
		return nil
	}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing destination not rejected: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "a", "file")); err != nil || string(data) != "original" {
		t.Fatalf("existing contents changed: %q, %v", data, err)
	}
}
