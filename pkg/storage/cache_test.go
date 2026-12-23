package storage_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/storage/local"
)

func newCache(t *testing.T) (*storage.Cache, *local.Store, string) {
	t.Helper()
	root := t.TempDir()
	store, err := local.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cache, err := storage.NewCache(store)
	if err != nil {
		t.Fatal(err)
	}
	return cache, store, root
}

func TestCacheScopesRetentionAndUpdates(t *testing.T) {
	cache, store, _ := newCache(t)
	ctx := context.Background()
	expiry := time.Now().Add(time.Hour).UTC()
	for _, item := range []struct{ scope, key, value string }{
		{"project-ab", "c", "one"}, {"project-a", "bc", "two"},
	} {
		if err := cache.Publish(ctx, item.scope, item.key, expiry, strings.NewReader(item.value)); err != nil {
			t.Fatal(err)
		}
	}
	if err := cache.Publish(ctx, "", "secret-key", expiry, strings.NewReader("x")); err == nil || strings.Contains(err.Error(), "secret-key") {
		t.Fatalf("invalid scope error exposed key: %v", err)
	}
	for _, item := range []struct{ scope, key, value string }{
		{"project-ab", "c", "one"}, {"project-a", "bc", "two"},
	} {
		var got bytes.Buffer
		if err := cache.Restore(ctx, item.scope, item.key, &got); err != nil || got.String() != item.value {
			t.Fatalf("restore = %q, %v", got.String(), err)
		}
	}
	if err := cache.Restore(ctx, "another-project", "c", io.Discard); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("cross-scope cache hit: %v", err)
	}
	records, err := store.List("cache", time.Now())
	if err != nil || len(records) != 2 || records[0].ID == records[1].ID || len(records[0].Metadata) != 0 || len(records[1].Metadata) != 0 {
		t.Fatalf("cache records: %#v %v", records, err)
	}
	created := make(map[string]time.Time)
	for _, record := range records {
		created[record.ID] = record.Created
	}
	if err := cache.Publish(ctx, "project-ab", "c", expiry.Add(time.Hour), strings.NewReader("invalid")); !errors.Is(err, storage.ErrCacheExpiryMismatch) {
		t.Fatalf("expiry changed: %v", err)
	}
	if err := cache.Publish(ctx, "project-ab", "c", expiry, strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}
	updated, err := store.List("cache", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range updated {
		if !record.Created.Equal(created[record.ID]) || !record.Expires.Equal(expiry) {
			t.Fatalf("retention changed: %+v", record)
		}
	}
	var result bytes.Buffer
	if err := cache.Restore(ctx, "project-ab", "c", &result); err != nil || result.String() != "new" {
		t.Fatalf("updated cache = %q, %v", result.String(), err)
	}
}

func TestCacheSupportsEmptyAndUnframedPayloads(t *testing.T) {
	cache, store, _ := newCache(t)
	ctx := context.Background()
	expiry := time.Now().Add(time.Hour)
	if err := cache.Publish(ctx, "scope", "key", expiry, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	var result bytes.Buffer
	if err := cache.Restore(ctx, "scope", "key", &result); err != nil || result.Len() != 0 {
		t.Fatalf("empty cache = %q, %v", result.String(), err)
	}
	records, err := store.List("cache", time.Now())
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %v, %v", records, err)
	}
	if _, err := store.Update(records[0], strings.NewReader("unframed payload")); err != nil {
		t.Fatal(err)
	}
	if err := cache.Restore(ctx, "scope", "key", &result); err != nil || result.String() != "unframed payload" {
		t.Fatalf("unframed cache = %q, %v", result.String(), err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestCacheBoundedAndCorruptReadsFail(t *testing.T) {
	_, store, root := newCache(t)
	const limit = 1 << 20
	cache, err := storage.NewCacheWithLimit(store, limit)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	expiry := time.Now().Add(time.Hour)
	if err := cache.Publish(ctx, "p", "k", expiry, strings.NewReader("original")); err != nil {
		t.Fatal(err)
	}
	if err := cache.Publish(ctx, "p", "k", expiry, io.LimitReader(zeroReader{}, limit+1)); !errors.Is(err, storage.ErrCacheTooLarge) {
		t.Fatalf("oversized update = %v", err)
	}
	var result bytes.Buffer
	if err := cache.Restore(ctx, "p", "k", &result); err != nil || result.String() != "original" {
		t.Fatalf("failed update changed record: %q, %v", result.String(), err)
	}
	ctxCanceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := cache.Restore(ctxCanceled, "p", "k", io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled restore = %v", err)
	}
	records, err := store.List("cache", time.Now())
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %v, %v", records, err)
	}
	if err := os.WriteFile(filepath.Join(root, "store", "blobs", records[0].Blob[:2], records[0].Blob[2:]), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	err = cache.Restore(ctx, "p", "k", io.Discard)
	if err == nil || errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("corruption misreported as miss: %v", err)
	}
}

func TestCacheLimitIsConfigurable(t *testing.T) {
	cache, store, _ := newCache(t)
	if cache.MaxBytes() != storage.MaxCacheBytes {
		t.Fatalf("default limit = %d", cache.MaxBytes())
	}
	ctx := context.Background()
	if err := cache.Publish(ctx, "p", "k", time.Now().Add(time.Hour), strings.NewReader("12345678")); err != nil {
		t.Fatal(err)
	}
	for limit, want := range map[int64]error{8: nil, 7: storage.ErrCacheTooLarge} {
		limited, err := storage.NewCacheWithLimit(store, limit)
		if err != nil {
			t.Fatal(err)
		}
		if err := limited.Restore(ctx, "p", "k", io.Discard); !errors.Is(err, want) {
			t.Errorf("restore with limit %d = %v, want %v", limit, err, want)
		}
	}
	for _, limit := range []int64{0, -1, storage.MaxCacheBytesCeiling + 1} {
		if _, err := storage.NewCacheWithLimit(store, limit); err == nil {
			t.Errorf("accepted limit %d", limit)
		}
	}
}

func TestCacheConcurrentPublishersRemainAtomic(t *testing.T) {
	cache, _, _ := newCache(t)
	expiry := time.Now().Add(time.Hour)
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < cap(errs); i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs <- cache.Publish(context.Background(), "project", "key", expiry, strings.NewReader(fmt.Sprintf("value-%d", i)))
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	succeeded := 0
	for err := range errs {
		if err == nil {
			succeeded++
		} else if !errors.Is(err, storage.ErrConflict) {
			t.Fatalf("unexpected publication error: %v", err)
		}
	}
	if succeeded == 0 {
		t.Fatal("no publication succeeded")
	}
	var result bytes.Buffer
	if err := cache.Restore(context.Background(), "project", "key", &result); err != nil || !strings.HasPrefix(result.String(), "value-") {
		t.Fatalf("invalid concurrent result %q: %v", result.String(), err)
	}
}

func TestCacheRecreationRejectsStaleUpdate(t *testing.T) {
	cache, store, _ := newCache(t)
	ctx := context.Background()
	expiry := time.Now().Add(time.Hour)
	if err := cache.Publish(ctx, "scope", "key", expiry, strings.NewReader("same")); err != nil {
		t.Fatal(err)
	}

	records, err := store.List("cache", time.Now())
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %v, %v", records, err)
	}
	stale := records[0]
	if err := store.Prune(expiry.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := cache.Publish(ctx, "scope", "key", expiry.Add(time.Hour), strings.NewReader("same")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(stale, strings.NewReader("stale")); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("stale update after recreation: %v", err)
	}
	var result bytes.Buffer
	if err := cache.Restore(ctx, "scope", "key", &result); err != nil || result.String() != "same" {
		t.Fatalf("recreated cache = %q, %v", result.String(), err)
	}
}

func TestCacheDeduplicatesAcrossKinds(t *testing.T) {
	cache, store, root := newCache(t)
	ctx := context.Background()
	now := time.Now()
	payload := "\x00exact original bytes\xff"
	var retained []storage.Record
	for _, kind := range []string{"logs", "runs", "artifacts"} {
		id := strings.Repeat("a", 64)
		if kind == "runs" {
			id = id[:32]
		}
		record, err := storage.Publish(store, storage.Record{
			Version: 1, Kind: kind, ID: id, Created: now, Expires: now.Add(2 * time.Hour),
		}, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		retained = append(retained, record)
	}
	for _, scope := range []string{"project-a", "project-b"} {
		if err := cache.Publish(ctx, scope, "key", now.Add(time.Hour), strings.NewReader(payload)); err != nil {
			t.Fatal(err)
		}
	}
	records, err := store.List("cache", now)
	if err != nil || len(records) != 2 {
		t.Fatalf("cache records = %v, %v", records, err)
	}
	for _, record := range append(records, retained...) {
		if record.Blob != retained[0].Blob {
			t.Fatalf("kind %s did not deduplicate", record.Kind)
		}
	}
	blobs, err := os.ReadDir(filepath.Join(root, "store", "blobs"))
	if err != nil || len(blobs) != 1 {
		t.Fatalf("shared blobs = %v, %v", blobs, err)
	}
	data, err := os.ReadFile(filepath.Join(root, "store", "blobs", retained[0].Blob[:2], retained[0].Blob[2:]))
	if err != nil || string(data) != payload {
		t.Fatalf("stored cache bytes = %q, %v", data, err)
	}
	if err := store.Prune(now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, record := range retained {
		var output bytes.Buffer
		if err := store.Read(record, &output); err != nil || output.String() != payload {
			t.Fatalf("cache prune lost shared %s blob: %q, %v", record.Kind, output.String(), err)
		}
	}
}
