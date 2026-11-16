package storage_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/storage/local"
)

func BenchmarkCacheRestore(b *testing.B) {
	store, err := local.Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = store.Close() })
	cache, err := storage.NewCache(store)
	if err != nil {
		b.Fatal(err)
	}
	const size = 64 << 10
	ctx := context.Background()
	if err := cache.Publish(ctx, "benchmark-project", "hit", time.Now().Add(time.Hour), bytes.NewReader(make([]byte, size))); err != nil {
		b.Fatal(err)
	}

	b.Run("hot-read", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(size)
		for i := 0; i < b.N; i++ {
			if err := cache.Restore(ctx, "benchmark-project", "hit", io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("miss", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := cache.Restore(ctx, "benchmark-project", "miss", io.Discard); !errors.Is(err, storage.ErrNotFound) {
				b.Fatalf("unexpected miss result: %v", err)
			}
		}
	})
}
