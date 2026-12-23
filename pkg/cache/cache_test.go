package cache_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/cache"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/storage/local"
)

func newCache(t *testing.T) *storage.Cache {
	t.Helper()
	store, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	c, err := storage.NewCache(store)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func writeFile(t *testing.T, root, name, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestSaveRestoreRoundTrip(t *testing.T) {
	c := newCache(t)
	ctx := context.Background()
	source := t.TempDir()
	writeFile(t, source, "deps/bin/tool", "tool", 0o700)
	writeFile(t, source, "deps/lib/a/b.txt", "data", 0o600)
	outside := filepath.Join(t.TempDir(), "secret")
	writeFile(t, filepath.Dir(outside), "secret", "secret", 0o600)
	if err := os.Symlink(outside, filepath.Join(source, "deps", "link")); err != nil {
		t.Fatal(err)
	}
	files := []string{"deps/bin/tool", "deps/lib/a/b.txt", "deps/link", "deps/vanished"}
	if err := cache.Save(ctx, c, "project", "key", source, files, time.Hour); err != nil {
		t.Fatal(err)
	}

	target := t.TempDir()
	writeFile(t, target, "deps/lib/a/b.txt", "stale", 0o644)
	found, err := cache.Restore(ctx, c, "project", "key", target)
	if err != nil || !found {
		t.Fatalf("restore = %v, %v", found, err)
	}
	for name, want := range map[string]struct {
		content string
		mode    os.FileMode
	}{"deps/bin/tool": {"tool", 0o755}, "deps/lib/a/b.txt": {"data", 0o644}} {
		path := filepath.Join(target, filepath.FromSlash(name))
		data, err := os.ReadFile(path)
		info, statErr := os.Stat(path)
		if err != nil || statErr != nil || string(data) != want.content {
			t.Fatalf("%s = %q, %v, %v", name, data, err, statErr)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != want.mode {
			t.Fatalf("%s mode = %v", name, info.Mode())
		}
	}
	for _, name := range []string{"deps/link", "deps/vanished"} {
		if _, err := os.Lstat(filepath.Join(target, filepath.FromSlash(name))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s restored: %v", name, err)
		}
	}
}

func TestSymbolicLinksRoundTrip(t *testing.T) {
	c := newCache(t)
	ctx := context.Background()
	source := t.TempDir()
	writeFile(t, source, "lib/v1/file", "data", 0o644)
	links := map[string]string{"bin/tool": "../lib/v1/file", "lib/current": "v1", "lib/dangling": "missing"}
	files := []string{"lib/v1/file"}
	if err := os.Mkdir(filepath.Join(source, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(source, filepath.FromSlash(name))); err != nil {
			t.Fatal(err)
		}
		files = append(files, name)
	}
	if err := cache.Save(ctx, c, "project", "key", source, files, time.Hour); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	writeFile(t, target, "other", "kept", 0o644)
	// An existing link and an existing file are both replaced, not followed.
	if err := os.MkdirAll(filepath.Join(target, "lib", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../other", filepath.Join(target, "lib", "v1", "file")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, target, "bin/tool", "stale", 0o644)
	if found, err := cache.Restore(ctx, c, "project", "key", target); err != nil || !found {
		t.Fatalf("restore = %v, %v", found, err)
	}
	for name, want := range links {
		got, err := os.Readlink(filepath.Join(target, filepath.FromSlash(name)))
		if err != nil || filepath.ToSlash(got) != want {
			t.Errorf("%s -> %q, %v; want %q", name, got, err, want)
		}
	}
	for name, want := range map[string]string{"other": "kept", "bin/tool": "data", "lib/current/file": "data"} {
		if data, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(name))); err != nil || string(data) != want {
			t.Errorf("%s = %q, %v; want %q", name, data, err, want)
		}
	}

	blocked := t.TempDir()
	writeFile(t, blocked, "lib/current/file", "kept", 0o644)
	if _, err := cache.Restore(ctx, c, "project", "key", blocked); err == nil {
		t.Fatal("replaced a directory with a link")
	}
}

func TestRestoreMiss(t *testing.T) {
	found, err := cache.Restore(context.Background(), newCache(t), "project", "missing", t.TempDir())
	if found || err != nil {
		t.Fatalf("miss = %v, %v", found, err)
	}
}

func TestRemove(t *testing.T) {
	c := newCache(t)
	ctx := context.Background()
	source := t.TempDir()
	writeFile(t, source, "file.txt", "cached", 0o644)
	if err := cache.Save(ctx, c, "project", "key", source, []string{"file.txt"}, time.Hour); err != nil {
		t.Fatal(err)
	}
	removed, err := c.Remove(ctx, "project", "key")
	if err != nil || !removed {
		t.Fatalf("remove = %v, %v", removed, err)
	}
	removed, err = c.Remove(ctx, "project", "key")
	if err != nil || removed {
		t.Fatalf("repeat remove = %v, %v", removed, err)
	}
	if _, err := c.Expiry(ctx, "project", "key"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("removed entry remains: %v", err)
	}
}

func TestExtractRejectsExistingFilesUnlessOverwrite(t *testing.T) {
	c := newCache(t)
	ctx := context.Background()
	source := t.TempDir()
	writeFile(t, source, "a.txt", "new-a", 0o644)
	writeFile(t, source, "b/c.txt", "new-c", 0o644)
	if err := cache.Save(ctx, c, "project", "key", source, []string{"a.txt", "b/c.txt"}, time.Hour); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	writeFile(t, target, "b/c.txt", "keep", 0o644)
	if _, err := cache.Extract(ctx, c, "project", "key", target, false); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("conflict = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(target, "a.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("conflicting extraction wrote files: %v", err)
	}
	files, err := cache.Extract(ctx, c, "project", "key", target, true)
	if err != nil || len(files) != 2 {
		t.Fatalf("overwrite = %v, %v", files, err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "b", "c.txt")); err != nil || string(data) != "new-c" {
		t.Fatalf("overwrite content = %q, %v", data, err)
	}
	if _, err := cache.Extract(ctx, c, "project", "missing", target, true); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("miss = %v", err)
	}
}

func TestSaveKeepsLiveExpiry(t *testing.T) {
	c := newCache(t)
	ctx := context.Background()
	source := t.TempDir()
	writeFile(t, source, "file", "one", 0o644)
	if err := cache.Save(ctx, c, "project", "key", source, []string{"file"}, time.Hour); err != nil {
		t.Fatal(err)
	}
	first, err := c.Expiry(ctx, "project", "key")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, source, "file", "two", 0o644)
	if err := cache.Save(ctx, c, "project", "key", source, []string{"file"}, 2*time.Hour); err != nil {
		t.Fatalf("re-save: %v", err)
	}
	if second, err := c.Expiry(ctx, "project", "key"); err != nil || !second.Equal(first) {
		t.Fatalf("expiry = %v, %v; want %v", second, err, first)
	}
	target := t.TempDir()
	if _, err := cache.Restore(ctx, c, "project", "key", target); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "file")); err != nil || string(data) != "two" {
		t.Fatalf("file = %q, %v", data, err)
	}
}

func TestRestoreRejectsUnsafeArchives(t *testing.T) {
	c := newCache(t)
	ctx := context.Background()
	link := func(name, target string) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target, Mode: 0o777}
	}
	for name, headers := range map[string][]*tar.Header{
		"parent":              {{Typeflag: tar.TypeReg, Name: "../escape", Mode: 0o644}},
		"absolute":            {{Typeflag: tar.TypeReg, Name: "/escape", Mode: 0o644}},
		"unclean":             {{Typeflag: tar.TypeReg, Name: "a/../escape", Mode: 0o644}},
		"absolute link":       {link("link", "/etc/passwd")},
		"parent link":         {link("link", "../x")},
		"nested parent link":  {link("a/link", "../../x")},
		"link outside":        {link("../link", "x")},
		"file beneath link":   {link("link", "dir"), {Typeflag: tar.TypeReg, Name: "link/file", Mode: 0o644}},
		"file before link":    {{Typeflag: tar.TypeReg, Name: "link/file", Mode: 0o644}, link("link", "dir")},
		"link beneath link":   {link("link", "."), link("link/up", "../x")},
		"duplicate link":      {link("link", "a"), link("link", "b")},
		"file replacing link": {link("link", "a"), {Typeflag: tar.TypeReg, Name: "link", Mode: 0o644}},
		"hard link":           {{Typeflag: tar.TypeLink, Name: "link", Linkname: "first", Mode: 0o644}},
		"dir":                 {{Typeflag: tar.TypeDir, Name: "dir", Mode: 0o755}},
		"setuid":              {{Typeflag: tar.TypeReg, Name: "file", Mode: 0o4755}},
		// tar.Writer drops GNU.sparse records; the key is patched in below.
		"sparse": {{Typeflag: tar.TypeReg, Name: "sparse", Mode: 0o644, Format: tar.FormatPAX,
			PAXRecords: map[string]string{"GNU.spars3.numblocks": "1", "GNU.spars3.map": "0,0", "GNU.spars3.size": "1099511627776"}}},
	} {
		t.Run(name, func(t *testing.T) {
			var archive bytes.Buffer
			writer := tar.NewWriter(&archive)
			// A valid entry first shows nothing is written before validation.
			for _, h := range append([]*tar.Header{{Typeflag: tar.TypeReg, Name: "first", Mode: 0o644}}, headers...) {
				if err := writer.WriteHeader(h); err != nil {
					t.Fatal(err)
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			patched := bytes.ReplaceAll(archive.Bytes(), []byte("GNU.spars3."), []byte("GNU.sparse."))
			if err := c.Publish(ctx, "project", name, time.Now().Add(time.Hour), bytes.NewReader(patched)); err != nil {
				t.Fatal(err)
			}
			target := t.TempDir()
			if found, err := cache.Restore(ctx, c, "project", name, target); !found || err == nil {
				t.Fatalf("restore = %v, %v", found, err)
			}
			if entries, _ := os.ReadDir(target); len(entries) != 0 {
				t.Fatalf("restored entries: %v", entries)
			}
		})
	}
}
