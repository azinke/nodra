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

type advanceBeforeRead struct {
	*Store
	advance func()
}

func (s advanceBeforeRead) Read(record storage.Record, dst io.Writer) error {
	s.advance()
	return s.Store.Read(record, dst)
}

func TestCacheExpiryBetweenLookupAndReadIsMiss(t *testing.T) {
	store := testStore(t)
	now := time.Now()
	store.now = func() time.Time { return now }
	expiry := now.Add(time.Hour)
	cache, err := storage.NewCache(advanceBeforeRead{Store: store, advance: func() { now = expiry }})
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Publish(context.Background(), "scope", "key", expiry, strings.NewReader("old")); err != nil {
		t.Fatal(err)
	}
	if err := cache.Restore(context.Background(), "scope", "key", io.Discard); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expiry between lookup and read = %v", err)
	}
}
