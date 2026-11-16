package storage_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/storage"
)

func expireCacheRecord(t *testing.T, store interface {
	List(string, time.Time) ([]storage.Record, error)
}, root string) {
	t.Helper()
	records, err := store.List("cache", time.Now())
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %v, %v", records, err)
	}
	old := records[0]
	old.Created = time.Now().Add(-2 * time.Hour)
	old.Expires = time.Now().Add(-time.Hour)
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "store", "records", "cache", old.ID+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCacheExpiredRecordReplacedWithoutPrune(t *testing.T) {
	cache, store, root := newCache(t)
	ctx := context.Background()
	expiry := time.Now().Add(time.Hour)
	if err := cache.Publish(ctx, "scope", "key", expiry, strings.NewReader("old")); err != nil {
		t.Fatal(err)
	}
	expireCacheRecord(t, store, root)
	unrelated := storage.Record{Version: 1, Kind: "logs", ID: strings.Repeat("a", 64),
		Created: time.Now().Add(-2 * time.Hour), Expires: expiry}
	unrelated, err := storage.Publish(store, unrelated, strings.NewReader("unrelated"))
	if err != nil {
		t.Fatal(err)
	}
	unrelated.Expires = time.Now().Add(-time.Hour)
	data, err := json.Marshal(unrelated)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "store", "records", "logs", unrelated.ID+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := cache.Restore(ctx, "scope", "key", io.Discard); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expired cache was not a miss: %v", err)
	}
	if err := cache.Publish(ctx, "scope", "key", expiry, strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("logs", unrelated.ID, time.Time{}); err != nil {
		t.Fatalf("unrelated expired record was pruned: %v", err)
	}
	var result bytes.Buffer
	if err := cache.Restore(ctx, "scope", "key", &result); err != nil || result.String() != "new" {
		t.Fatalf("replacement = %q, %v", result.String(), err)
	}
}
