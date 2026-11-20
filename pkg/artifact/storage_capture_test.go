//go:build linux || windows

package artifact_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/storage/local"
)

func TestWorkspacePublicationBoundsAndCancellation(t *testing.T) {
	workspace := t.TempDir()
	store, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := artifact.Identity{RunID: "run", JobID: "job", Attempt: 1}
	limits := artifact.Limits{Files: 5, FileBytes: 1 << 20, TotalBytes: 4 << 20}
	paths := []string{"a", "b", "c", "d", "empty"}
	for _, name := range paths {
		path := filepath.Join(workspace, name)
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if name != "empty" {
			if err := os.Truncate(path, limits.FileBytes); err != nil {
				t.Fatal(err)
			}
		}
	}
	output, err := artifact.NewOutput(paths, artifact.OnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := artifact.PublishWorkspace(context.Background(), store, "project", workspace, id, output, limits)
	if err != nil {
		t.Fatal(err)
	}
	if err := stored.Copy(context.Background(), "empty", io.Discard); err != nil {
		t.Fatalf("empty file at byte limit: %v", err)
	}
	if err := os.Truncate(filepath.Join(workspace, "a"), limits.FileBytes+1); err != nil {
		t.Fatal(err)
	}
	id.Attempt++
	if _, err := artifact.PublishWorkspace(context.Background(), store, "project", workspace, id, output, limits); err == nil {
		t.Fatal("oversized file was accepted")
	}
	if err := os.Truncate(filepath.Join(workspace, "a"), limits.FileBytes); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "empty"), []byte{1}, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := artifact.PublishWorkspace(context.Background(), store, "project", workspace, id, output, limits); !errors.Is(err, artifact.ErrLimit) {
		t.Fatalf("total limit: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := artifact.PublishWorkspace(ctx, store, "project", workspace, id, output, limits); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled publication: %v", err)
	}
}

func BenchmarkPublishWorkspace64KiB(b *testing.B) {
	workspace := b.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "payload"), make([]byte, 64<<10), 0600); err != nil {
		b.Fatal(err)
	}
	store, err := local.Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := store.Close(); err != nil {
			b.Error(err)
		}
	})
	output, err := artifact.NewOutput([]string{"payload"}, artifact.OnSuccess)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(64 << 10)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := artifact.PublishWorkspace(context.Background(), store, "benchmark", workspace,
			artifact.Identity{RunID: "run", JobID: "job", Attempt: i + 1}, output, artifact.DefaultLimits())
		if err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		if err := store.Prune(time.Now().Add(25 * time.Hour)); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

func TestPublishAndReplayAfterStoreReopen(t *testing.T) {
	workspace := t.TempDir()
	path := filepath.Join(workspace, "result")
	if err := os.WriteFile(path, []byte("producer result"), 0600); err != nil {
		t.Fatal(err)
	}
	output, err := artifact.NewOutput([]string{"result"}, artifact.OnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	id := artifact.Identity{RunID: "r", JobID: "producer", Attempt: 2}
	storeRoot := t.TempDir()
	store, err := local.Open(storeRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := artifact.PublishWorkspace(context.Background(), store, "project", workspace, id, output, artifact.DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err = local.Open(storeRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	published, err := artifact.Load(context.Background(), store, "project", id)
	if err != nil {
		t.Fatal(err)
	}
	var result bytes.Buffer
	if err := published.Copy(context.Background(), "result", &result); err != nil || result.String() != "producer result" {
		t.Fatalf("replayed %q: %v", result.String(), err)
	}
}
