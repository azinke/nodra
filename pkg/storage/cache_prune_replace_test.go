package storage_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/storage/local"
)

type pruneBeforeReplace struct{ *local.Store }

func (s pruneBeforeReplace) ReplaceExpired(record storage.Record, expiry time.Time, source io.Reader) (storage.Record, error) {
	if err := s.Prune(time.Now()); err != nil {
		return storage.Record{}, err
	}
	return s.Store.ReplaceExpired(record, expiry, source)
}

func TestCachePruneDuringExpiredReplacementIsConflict(t *testing.T) {
	cache, store, root := newCache(t)
	expiry := time.Now().Add(time.Hour)
	if err := cache.Publish(context.Background(), "scope", "key", expiry, strings.NewReader("old")); err != nil {
		t.Fatal(err)
	}
	expireCacheRecord(t, store, root)
	cache, err := storage.NewCache(pruneBeforeReplace{store})
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Publish(context.Background(), "scope", "key", expiry, strings.NewReader("new")); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("pruned stale replacement = %v", err)
	}
	if err := cache.Publish(context.Background(), "scope", "key", expiry, strings.NewReader("retry")); err != nil {
		t.Fatalf("retry after prune = %v", err)
	}
}
