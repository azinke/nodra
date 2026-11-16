package local

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/storage"
)

func TestExpiredCacheReplacementChecksExpiryBeforeCommit(t *testing.T) {
	store := testStore(t)
	now := time.Now()
	store.now = func() time.Time { return now }
	cache, err := storage.NewCache(store)
	if err != nil {
		t.Fatal(err)
	}
	oldExpiry := now.Add(time.Hour)
	if err := cache.Publish(context.Background(), "scope", "key", oldExpiry, strings.NewReader("old")); err != nil {
		t.Fatal(err)
	}
	records, err := store.List("cache", now)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %v, %v", records, err)
	}
	now = oldExpiry.Add(time.Second)
	if err := cache.Restore(context.Background(), "scope", "key", io.Discard); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expired entry reported incorrectly: %v", err)
	}
	newExpiry := now.Add(time.Hour)
	advanced := false
	checks := 0
	store.now = func() time.Time {
		if !advanced {
			return now
		}
		checks++
		if checks == 1 {
			return now
		}
		return newExpiry.Add(time.Second)
	}
	source := advanceReader{reader: strings.NewReader("late"), advance: func() { advanced = true }}
	if err := cache.Publish(context.Background(), "scope", "key", newExpiry, source); !errors.Is(err, storage.ErrCacheExpired) {
		t.Fatalf("expired replacement = %v", err)
	}
	if checks != 2 {
		t.Fatalf("replacement did not reach final expiry check: %d checks", checks)
	}
	retained, err := store.Lookup("cache", records[0].ID, time.Time{})
	if err != nil || retained.Blob != records[0].Blob || !retained.Expires.Equal(oldExpiry) {
		t.Fatalf("expired replacement changed old record: %+v, %v", retained, err)
	}
}
