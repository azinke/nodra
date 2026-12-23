//go:build linux

package artifact_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/storage/local"
)

func TestMaterializePreservesExecutableAndReplacesFiles(t *testing.T) {
	producer := t.TempDir()
	if err := os.MkdirAll(filepath.Join(producer, "bin", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}

	for name, mode := range map[string]os.FileMode{"bin/tool": 0o700, "bin/sub/data": 0o600} {
		if err := os.WriteFile(filepath.Join(producer, filepath.FromSlash(name)), []byte(name), mode); err != nil {
			t.Fatal(err)
		}
	}
	store, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	output, err := artifact.NewOutput([]string{"bin/tool", "bin/sub/data"}, artifact.OnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	id := artifact.Identity{RunID: "run", JobID: "build", Attempt: 1}
	ctx := context.Background()
	if _, err := artifact.PublishWorkspace(ctx, store, "scope", producer, id, output, artifact.DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	stored, err := artifact.Load(ctx, store, "scope", id)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.Executable("bin/tool") || stored.Executable("bin/sub/data") || stored.Executable("missing") {
		t.Fatal("executable bits not recorded")
	}

	consumer := t.TempDir()
	if err := os.MkdirAll(filepath.Join(consumer, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(consumer, "bin", "tool"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := artifact.Materialize(ctx, stored, consumer); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{"bin/tool": 0o755, "bin/sub/data": 0o644} {
		path := filepath.Join(consumer, filepath.FromSlash(name))
		data, err := os.ReadFile(path)
		info, statErr := os.Stat(path)
		if err != nil || statErr != nil || string(data) != name || info.Mode().Perm() != mode {
			t.Fatalf("%s = %q %v %v %v", name, data, info, err, statErr)
		}
	}

	escaped := t.TempDir()
	blocked := t.TempDir()
	if err := os.Symlink(escaped, filepath.Join(blocked, "bin")); err != nil {
		t.Fatal(err)
	}
	if err := artifact.Materialize(ctx, stored, blocked); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(filepath.Join(blocked, "bin")); err != nil || !info.IsDir() {
		t.Fatalf("symlinked directory was not replaced: %v, %v", info, err)
	}
	if entries, _ := os.ReadDir(escaped); len(entries) != 0 {
		t.Fatalf("wrote outside the workspace: %v", entries)
	}
}

func TestExtractPreflightsConflictsAndSupportsOverwrite(t *testing.T) {
	store, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	stored, err := artifact.Publish(ctx, store, "scope", snapshot{
		id:    artifact.Identity{RunID: "run", JobID: "build", Attempt: 1},
		files: map[string]string{"out/a": "new a", "out/b": "new b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir()
	if err := os.Mkdir(filepath.Join(destination, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(destination, "out", "b")
	if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := artifact.Extract(ctx, stored, destination, false); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing destination was not rejected: %v", err)
	}
	if data, err := os.ReadFile(existing); err != nil || string(data) != "keep" {
		t.Fatalf("changed existing file: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(destination, "out", "a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrote an earlier file before finding the conflict: %v", err)
	}
	if err := artifact.Extract(ctx, stored, destination, true); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if data, err := os.ReadFile(filepath.Join(destination, "out", name)); err != nil || string(data) != "new "+name {
			t.Fatalf("forced extraction %s: %q, %v", name, data, err)
		}
	}
	blocked, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(blocked, "out")); err != nil {
		t.Fatal(err)
	}
	if err := artifact.Extract(ctx, stored, blocked, false); err == nil {
		t.Fatal("extracted through a symlinked directory")
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("wrote outside extraction destination: %v, %v", entries, err)
	}
}
