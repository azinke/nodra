//go:build linux || windows

package artifact_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/storage/local"
)

func TestPublishWorkspaceUsesSharedStoreAndIsolatesScopes(t *testing.T) {
	workspace := t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, "out"), 0700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(workspace, "out", "result"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	output, err := artifact.NewOutput([]string{"out/result"}, artifact.OnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	id := artifact.Identity{RunID: "private-run", JobID: "private-job", Attempt: 1}
	if _, err := artifact.PublishWorkspace(context.Background(), store, "private-scope", workspace, id, output, artifact.DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "out", "result"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	stored, err := artifact.Load(context.Background(), store, "private-scope", id)
	if err != nil {
		t.Fatal(err)
	}
	var result bytes.Buffer
	if err := stored.Copy(context.Background(), "out/result", &result); err != nil || result.String() != "original" {
		t.Fatalf("stored artifact = %q, err=%v", result.String(), err)
	}
	if _, err := artifact.Load(context.Background(), store, "other-scope", id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("cross-scope lookup = %v", err)
	}
	records, err := store.List("artifacts", time.Now())
	if err != nil || len(records) != 1 {
		t.Fatalf("artifact records = %d, err=%v", len(records), err)
	}
	var manifest bytes.Buffer
	if err := store.Read(records[0], &manifest); err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private-run", "private-job", "private-scope"} {
		if strings.Contains(manifest.String(), private) {
			t.Fatal("artifact manifest contains a raw identity or scope")
		}
	}
}

func TestPublishWorkspaceDoesNotPublishPartialManifest(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "first"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	output, err := artifact.NewOutput([]string{"first", "missing"}, artifact.OnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	id := artifact.Identity{RunID: "run", JobID: "job", Attempt: 1}
	if _, err := artifact.PublishWorkspace(context.Background(), store, "project", workspace, id, output, artifact.DefaultLimits()); err == nil {
		t.Fatal("missing artifact was accepted")
	}
	if _, err := artifact.Load(context.Background(), store, "project", id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("partial artifact manifest became visible: %v", err)
	}
}

type swappingStore struct {
	storage.Store
	swap func() error
}

func (s *swappingStore) NewWriter() (storage.Writer, error) {
	writer, err := s.Store.NewWriter()
	if err != nil {
		return nil, err
	}
	return &swappingWriter{Writer: writer, store: s}, nil
}

type swappingWriter struct {
	storage.Writer
	store *swappingStore
}

func (w *swappingWriter) Commit(record storage.Record) (storage.Record, error) {
	result, err := w.Writer.Commit(record)
	if err == nil && w.store.swap != nil {
		swap := w.store.swap
		w.store.swap = nil
		err = swap()
	}
	return result, err
}

func TestPublishWorkspacePinsRootForEntirePublication(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "workspace")
	replacement := filepath.Join(parent, "replacement")
	for _, root := range []string{workspace, replacement} {
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []struct{ root, name, data string }{
		{workspace, "first", "first"},
		{workspace, "second", "original"},
		{replacement, "second", "replacement"},
	} {
		if err := os.WriteFile(filepath.Join(item.root, item.name), []byte(item.data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	attempted := false
	wrapped := &swappingStore{Store: store}
	wrapped.swap = func() error {
		attempted = true
		err := os.Rename(workspace, filepath.Join(parent, "old"))
		if runtime.GOOS == "windows" {
			if err == nil {
				return errors.New("pinned workspace was renamed")
			}
			return nil
		}
		if err != nil {
			return err
		}
		return os.Rename(replacement, workspace)
	}
	output, err := artifact.NewOutput([]string{"first", "second"}, artifact.OnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	id := artifact.Identity{RunID: "run", JobID: "job", Attempt: 1}
	published, err := artifact.PublishWorkspace(context.Background(), wrapped, "project", workspace, id, output, artifact.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if !attempted {
		t.Fatal("workspace replacement was not attempted")
	}
	var result bytes.Buffer
	if err := published.Copy(context.Background(), "second", &result); err != nil || result.String() != "original" {
		t.Fatalf("published mixed workspace: %q, %v", result.String(), err)
	}
}
