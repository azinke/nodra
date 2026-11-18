package storage_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/storage/local"
)

type pruneBeforeRead struct {
	*local.Store
	pruneAt time.Time
}

func (s pruneBeforeRead) Read(record storage.Record, dst io.Writer) error {
	if err := s.Prune(s.pruneAt); err != nil {
		return err
	}
	return s.Store.Read(record, dst)
}

func TestCachePruneRaceIsMissButMissingBlobIsFailure(t *testing.T) {
	cache, store, root := newCache(t)
	ctx := context.Background()
	expiry := time.Now().Add(time.Hour)
	if err := cache.Publish(ctx, "scope", "key", expiry, strings.NewReader("value")); err != nil {
		t.Fatal(err)
	}
	records, err := store.List("cache", time.Now())
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %v, %v", records, err)
	}
	if err := os.Remove(filepath.Join(root, "store", "blobs", records[0].Blob[:2], records[0].Blob[2:])); err != nil {
		t.Fatal(err)
	}
	if err := cache.Restore(ctx, "scope", "key", io.Discard); err == nil || errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing blob reported as miss: %v", err)
	}
	racing, err := storage.NewCache(pruneBeforeRead{Store: store, pruneAt: expiry.Add(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if err := racing.Restore(ctx, "scope", "key", io.Discard); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("pruned record was not a miss: %v", err)
	}
}
