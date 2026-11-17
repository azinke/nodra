//go:build linux

package artifact_test

import (
	"context"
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
	if _, err := artifact.PublishWorkspace(ctx, store, "scope", producer, id, output); err != nil {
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
	if err := artifact.Materialize(ctx, stored, blocked); err == nil {
		t.Fatal("materialized through a symlinked directory")
	}
	if entries, _ := os.ReadDir(escaped); len(entries) != 0 {
		t.Fatalf("wrote outside the workspace: %v", entries)
	}
}
