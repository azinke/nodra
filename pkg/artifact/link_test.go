//go:build linux || windows

package artifact_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/storage/local"
)

// linkSnapshot marks some files of a snapshot as symbolic links.
type linkSnapshot struct {
	snapshot
	links map[string]bool
}

func (s linkSnapshot) Paths() []string {
	var paths []string
	for name := range s.files {
		paths = append(paths, name)
	}
	return paths
}
func (s linkSnapshot) Symlink(name string) bool { return s.links[name] }

func openLinkStore(t *testing.T) *local.Store {
	t.Helper()
	store, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func symlink(t *testing.T, root, name, target string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.FromSlash(target), path); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
}

func TestSymbolicLinksRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := openLinkStore(t)
	producer := t.TempDir()
	links := map[string]string{"bin/tool": "../lib/v1/file", "lib/current": "v1", "lib/dangling": "missing"}
	paths := []string{"lib/v1/file"}
	for name, target := range links {
		symlink(t, producer, name, target)
		paths = append(paths, name)
	}
	if err := os.MkdirAll(filepath.Join(producer, "lib", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(producer, "lib", "v1", "file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	output, err := artifact.NewOutput(paths, artifact.OnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	id := artifact.Identity{RunID: "run", JobID: "build", Attempt: 1}
	if _, err := artifact.PublishWorkspace(ctx, store, "scope", producer, id, output, artifact.DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	stored, err := artifact.Load(ctx, store, "scope", id)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.Symlink("bin/tool") || stored.Executable("bin/tool") || stored.Symlink("lib/v1/file") || stored.Symlink("missing") {
		t.Fatal("symbolic links not recorded")
	}
	// Republishing a stored artifact keeps its links.
	if stored, err = artifact.Publish(ctx, store, "copy", stored); err != nil {
		t.Fatal(err)
	}

	consumer := t.TempDir()
	if err := os.WriteFile(filepath.Join(consumer, "other"), []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Existing links are replaced, not followed.
	symlink(t, consumer, "bin/tool", "../other")
	symlink(t, consumer, "lib/v1/file", "../../other")
	if err := artifact.Extract(ctx, stored, consumer, false); err == nil {
		t.Fatal("replaced existing links without overwrite")
	}
	if err := artifact.Materialize(ctx, stored, consumer); err != nil {
		t.Fatal(err)
	}
	for name, want := range links {
		got, err := os.Readlink(filepath.Join(consumer, filepath.FromSlash(name)))
		if err != nil || filepath.ToSlash(got) != want {
			t.Errorf("%s -> %q, %v; want %q", name, got, err, want)
		}
	}
	for name, want := range map[string]string{"other": "kept", "bin/tool": "data", "lib/current/file": "data"} {
		if data, err := os.ReadFile(filepath.Join(consumer, filepath.FromSlash(name))); err != nil || string(data) != want {
			t.Errorf("%s = %q, %v; want %q", name, data, err, want)
		}
	}

	blocked := t.TempDir()
	if err := os.MkdirAll(filepath.Join(blocked, "lib", "current"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := artifact.Materialize(ctx, stored, blocked); err == nil {
		t.Fatal("replaced a directory with a link")
	}
}

func TestPublishWorkspaceRejectsUnsafeLinks(t *testing.T) {
	workspace := t.TempDir()
	symlink(t, workspace, "parent", "../x")
	symlink(t, workspace, "absolute", filepath.Join(workspace, "file"))
	symlink(t, workspace, "dir", ".")
	if err := os.WriteFile(filepath.Join(workspace, "file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"parent", "absolute", "dir/file"} {
		output, err := artifact.NewOutput([]string{name}, artifact.OnSuccess)
		if err != nil {
			t.Fatal(err)
		}
		id := artifact.Identity{RunID: "run", JobID: name, Attempt: 1}
		if _, err := artifact.PublishWorkspace(context.Background(), openLinkStore(t), "scope", workspace, id, output, artifact.DefaultLimits()); err == nil {
			t.Errorf("published %q", name)
		}
	}
}

func TestPublishRejectsUnsafeLinkSnapshots(t *testing.T) {
	for name, test := range map[string]struct {
		files map[string]string
		links []string
	}{
		"parent":            {map[string]string{"link": "../x"}, []string{"link"}},
		"absolute":          {map[string]string{"link": "/x"}, []string{"link"}},
		"empty":             {map[string]string{"link": ""}, []string{"link"}},
		"too long":          {map[string]string{"link": strings.Repeat("x", 5000)}, []string{"link"}},
		"file beneath link": {map[string]string{"link": "dir", "link/a/file": "data"}, []string{"link"}},
		"link beneath link": {map[string]string{"link": "dir", "link/up": "../x"}, []string{"link", "link/up"}},
	} {
		t.Run(name, func(t *testing.T) {
			source := linkSnapshot{snapshot{id: artifact.Identity{RunID: "run", JobID: "build", Attempt: 1}, files: test.files}, map[string]bool{}}
			for _, link := range test.links {
				source.links[link] = true
			}
			if _, err := artifact.Publish(context.Background(), openLinkStore(t), "scope", source); err == nil {
				t.Fatal("published an unsafe link")
			}
		})
	}
}

func TestStoredLinksAreValidatedAgain(t *testing.T) {
	ctx := context.Background()
	id := artifact.Identity{RunID: "run", JobID: "build", Attempt: 1}
	for name, files := range map[string]map[string]string{
		"escaping target":   {"file": "data", "link": "../x"},
		"file beneath link": {"link": "dir", "link/file": "data"},
	} {
		t.Run(name, func(t *testing.T) {
			store := openLinkStore(t)
			if _, err := artifact.Publish(ctx, store, "scope", linkSnapshot{snapshot: snapshot{id: id, files: files}}); err != nil {
				t.Fatal(err)
			}
			records, err := store.List("artifacts", time.Now())
			if err != nil || len(records) != 1 {
				t.Fatalf("artifact records = %v, %v", records, err)
			}
			var manifest bytes.Buffer
			if err := store.Read(records[0], &manifest); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(manifest.String(), "symlink") {
				t.Fatalf("manifest without links mentions them: %s", manifest.String())
			}
			const link = `"path":"link",`
			edited := strings.Replace(manifest.String(), link, link+`"symlink":true,`, 1)
			if _, err := store.Update(records[0], strings.NewReader(edited)); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			stored, err := artifact.Load(ctx, store, "scope", id)
			if err == nil {
				err = artifact.Materialize(ctx, stored, root)
			}
			if err == nil || !strings.Contains(err.Error(), "symbolic link") {
				t.Fatalf("restored an unsafe manifest: %v", err)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
				t.Fatalf("rejected artifact wrote %v, %v", entries, err)
			}
		})
	}
}
