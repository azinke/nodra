package fsroot_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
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

func TestValidLink(t *testing.T) {
	for _, test := range []struct {
		name, target string
		want         bool
	}{
		{"link", "file", true},
		{"link", "missing/file", true},
		{"link", ".", true},
		{"a/link", "..", true},
		{"a/b/link", "../../c", true},
		{"a/link", "./../b//c/", true},
		{"link", "", false},
		{"link", "..", false},
		{"link", "../x", false},
		{"a/link", "../../x", false},
		{"link", "/etc/passwd", false},
		// The file system resolves "a" first, which may itself be a link.
		{"link", "a/..", false},
		{"b/link", "a/../c", false},
		{"link", `a\b`, false},
		{"link", "a\x00b", false},
		{"link", strings.Repeat("a", fsroot.MaxLinkBytes), true},
		{"link", strings.Repeat("a", fsroot.MaxLinkBytes+1), false},
	} {
		if got := fsroot.ValidLink(test.name, test.target); got != test.want {
			t.Errorf("ValidLink(%q, %.40q) = %t", test.name, test.target, got)
		}
	}
}

func TestWriteLinks(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", filepath.Join(dir, "link")); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	check := func(name, want string) {
		t.Helper()
		target, err := os.Readlink(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil || filepath.ToSlash(target) != want {
			t.Fatalf("%s -> %q, %v; want %q", name, target, err, want)
		}
	}
	create := func(name, target string) error {
		return fsroot.CreateLinks(t.Context(), root, []fsroot.Link{{Name: name, Target: target}})
	}
	write := func(name, target string) error {
		return fsroot.WriteLinks(t.Context(), root, []fsroot.Link{{Name: name, Target: target}})
	}
	if err := create("link", "other"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing link not rejected: %v", err)
	}
	check("link", "file")
	if err := write("link", "a/b"); err != nil {
		t.Fatal(err)
	}
	check("link", "a/b")
	if err := create("a/b/up", "../../file"); err != nil {
		t.Fatal(err)
	}
	check("a/b/up", "../../file")
	if err := create("link/below", "file"); err == nil {
		t.Fatal("created an entry through a link")
	}
	// A link in place of a parent is replaced, and its target is left alone.
	if err := os.Mkdir(filepath.Join(dir, "target"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := write("parent", "target"); err != nil {
		t.Fatal(err)
	}
	if err := write("parent/below", "../file"); err != nil {
		t.Fatal(err)
	}
	check("parent/below", "../file")
	if entries, err := os.ReadDir(filepath.Join(dir, "target")); err != nil || len(entries) != 0 {
		t.Fatalf("wrote through a link: %v, %v", entries, err)
	}
	// Chains, cycles and dangling links are all created, whatever their order.
	if err := fsroot.WriteLinks(t.Context(), root, []fsroot.Link{
		{Name: "chain", Target: "middle"}, {Name: "cycle", Target: "cycle"}, {Name: "dangling", Target: "missing"},
		{Name: "middle", Target: "target"},
	}); err != nil {
		t.Fatal(err)
	}
	check("cycle", "cycle")
	check("dangling", "missing")
	if info, err := os.Stat(filepath.Join(dir, "chain")); err != nil || !info.IsDir() {
		t.Fatalf("chained link does not lead to the directory: %v, %v", info, err)
	}
	if err := write("a", "file"); err == nil {
		t.Fatal("replaced a directory")
	}
	if err := write("link", "../file"); err == nil {
		t.Fatal("created a link leaving the root")
	}
	// Writing over a link replaces it and leaves its target alone.
	if err := write("link", "file"); err != nil {
		t.Fatal(err)
	}
	if err := fsroot.WriteFile(root, "link", 0o644, func(w io.Writer) error { _, err := io.WriteString(w, "new"); return err }); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"file": "kept", "link": "new"} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != want {
			t.Fatalf("%s = %q, %v", name, data, err)
		}
	}
}
