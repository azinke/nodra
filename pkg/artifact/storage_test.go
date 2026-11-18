package artifact_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/storage/local"
)

type snapshot struct {
	id    artifact.Identity
	files map[string]string
	fail  bool
}

func TestLogsArtifactsAndCacheShareBlobLifecycle(t *testing.T) {
	root := t.TempDir()
	store, err := local.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	log, err := storage.Publish(store, storage.Record{
		Version: 1, Kind: "logs", ID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Created: now, Expires: now.Add(48 * time.Hour),
	}, bytes.NewBufferString("same"))
	if err != nil {
		t.Fatal(err)
	}
	s := snapshot{id: artifact.Identity{RunID: "run", JobID: "job", Attempt: 1},
		files: map[string]string{"out/a": "same", "out/b": "same"}}
	artifactFiles, err := artifact.Publish(context.Background(), store, "project", s)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := storage.NewCache(store)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Publish(context.Background(), "project", "key", now.Add(time.Hour), bytes.NewBufferString("same")); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"artifactfiles", "cache"} {
		records, err := store.List(kind, now)
		if err != nil || len(records) == 0 {
			t.Fatalf("%s records: %v, %v", kind, records, err)
		}
		for _, record := range records {
			if record.Blob != log.Blob {
				t.Fatalf("%s did not reuse log blob: %s != %s", kind, record.Blob, log.Blob)
			}
		}
	}
	blobs, err := filepath.Glob(filepath.Join(root, "store", "blobs", "*", "*"))
	if err != nil || len(blobs) != 2 {
		t.Fatalf("want one content blob and one manifest, got %d: %v", len(blobs), err)
	}
	var workers sync.WaitGroup
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			var data bytes.Buffer
			if err := artifactFiles.Copy(context.Background(), "out/a", &data); err != nil || data.String() != "same" {
				t.Errorf("concurrent artifact replay: %q, %v", data.String(), err)
			}
		}()
	}
	workers.Wait()
	if err := store.Prune(now.Add(25 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	if err := store.Read(log, &data); err != nil || data.String() != "same" {
		t.Fatalf("pruning artifacts/cache removed a log's shared bytes: %q, %v", data.String(), err)
	}
	if err := store.Prune(now.Add(49 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	blobs, err = filepath.Glob(filepath.Join(root, "store", "blobs", "*", "*"))
	if err != nil || len(blobs) != 0 {
		t.Fatalf("unreferenced shared blobs were not pruned: %d, %v", len(blobs), err)
	}
}

func TestStoredArtifactRejectsCorruptBlob(t *testing.T) {
	root := t.TempDir()
	store, err := local.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := snapshot{id: artifact.Identity{RunID: "run", JobID: "job", Attempt: 1},
		files: map[string]string{"out/a": "same", "out/b": "same"}}
	stored, err := artifact.Publish(context.Background(), store, "project", s)
	if err != nil {
		t.Fatal(err)
	}
	files, err := store.List("artifactfiles", time.Now())
	if err != nil || len(files) == 0 {
		t.Fatalf("artifact records: %v, %v", files, err)
	}
	if err := os.WriteFile(filepath.Join(root, "store", "blobs", files[0].Blob[:2], files[0].Blob[2:]), []byte("evil"), 0600); err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	if err := stored.Copy(context.Background(), "out/a", &data); err == nil || data.Len() != 0 {
		t.Fatalf("corrupt bytes replayed: %q, %v", data.String(), err)
	}
	destination := t.TempDir()
	if err := artifact.Extract(context.Background(), stored, destination, false); err == nil {
		t.Fatal("extracted a corrupt artifact")
	}
	if _, err := os.Stat(filepath.Join(destination, "out", "a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt extraction left a partial file: %v", err)
	}
}

func (s snapshot) Identity() artifact.Identity { return s.id }
func (s snapshot) Paths() []string             { return []string{"out/a", "out/b"} }
func (s snapshot) Size(p string) (int64, bool) { v, ok := s.files[p]; return int64(len(v)), ok }
func (s snapshot) Digest(p string) ([32]byte, bool) {
	v, ok := s.files[p]
	return sha256.Sum256([]byte(v)), ok
}
func (s snapshot) Copy(_ context.Context, p string, dst io.Writer) error {
	if s.fail && p == "out/b" {
		return errors.New("capture failed")
	}
	_, err := io.WriteString(dst, s.files[p])
	return err
}

func TestSharedStoreAttemptPublication(t *testing.T) {
	store, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := artifact.Identity{RunID: "run", JobID: "build", Attempt: 1}
	s := snapshot{id: id, files: map[string]string{"out/a": "same", "out/b": "same"}}
	if _, err := artifact.Publish(context.Background(), store, "project-a", s); err != nil {
		t.Fatal(err)
	}
	s.files["out/a"] = "modified"
	loaded, err := artifact.Load(context.Background(), store, "project-a", id)
	if err != nil || loaded.Identity() != id || !reflect.DeepEqual(loaded.Paths(), []string{"out/a", "out/b"}) {
		t.Fatalf("load = %#v, %v", loaded, err)
	}
	var b bytes.Buffer
	if err := loaded.Copy(context.Background(), "out/a", &b); err != nil || b.String() != "same" {
		t.Fatalf("copy = %q, %v", b.String(), err)
	}
	paths := loaded.Paths()
	paths[0] = "../changed"
	if got, ok := loaded.Size("out/a"); !ok || got != 4 {
		t.Fatalf("stored size = %d, %t", got, ok)
	}
	if got, ok := loaded.Digest("out/a"); !ok || got != sha256.Sum256([]byte("same")) {
		t.Fatalf("stored digest = %x, %t", got, ok)
	}
	records, err := store.List("artifactfiles", time.Now())
	if err != nil || len(records) != 2 || records[0].Blob != records[1].Blob {
		t.Fatalf("expected shared CAS blob: %#v %v", records, err)
	}
	if _, err := artifact.Publish(context.Background(), store, "project-a", s); err == nil {
		t.Fatal("duplicate attempt publication succeeded")
	}
	if _, err := artifact.Load(context.Background(), store, "project-b", id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("cross-scope lookup succeeded: %v", err)
	}
	if _, err := artifact.Publish(context.Background(), store, "project-b", s); err != nil {
		t.Fatalf("publication in another scope failed: %v", err)
	}
	if _, err := artifact.Publish(context.Background(), store, "", s); err == nil {
		t.Fatal("empty scope accepted")
	}
	id.Attempt++
	if _, err := artifact.Load(context.Background(), store, "project-a", id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("attempt lookup must not fall back: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := loaded.Copy(ctx, "out/a", io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled copy: %v", err)
	}
	if err := store.Prune(time.Now().Add(25 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := artifact.Load(context.Background(), store, "project-a", s.id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expired manifest retained: %v", err)
	}
}

func TestFailedCaptureDoesNotPublishManifest(t *testing.T) {
	store, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := snapshot{id: artifact.Identity{RunID: "run", JobID: "job", Attempt: 1}, files: map[string]string{"out/a": "a", "out/b": "b"}, fail: true}
	if _, err := artifact.Publish(context.Background(), store, "project-a", s); err == nil {
		t.Fatal("failed capture succeeded")
	}
	if _, err := artifact.Load(context.Background(), store, "project-a", s.id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("partial manifest became visible: %v", err)
	}
}
