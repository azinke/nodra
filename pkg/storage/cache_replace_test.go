package storage_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/storage"
)

type blockedSource struct {
	reader  io.Reader
	started chan struct{}
	release chan struct{}
	waited  bool
}

func (s *blockedSource) Read(p []byte) (int, error) {
	if !s.waited {
		s.waited = true
		close(s.started)
		<-s.release
	}
	return s.reader.Read(p)
}

func TestCacheExpiredReplacementRejectsConcurrentStalePublisher(t *testing.T) {
	cache, store, root := newCache(t)
	ctx := context.Background()
	expiry := time.Now().Add(time.Hour)
	if err := cache.Publish(ctx, "scope", "key", expiry, strings.NewReader("old")); err != nil {
		t.Fatal(err)
	}
	expireCacheRecord(t, store, root)
	slow := &blockedSource{reader: strings.NewReader("stale"), started: make(chan struct{}), release: make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- cache.Publish(ctx, "scope", "key", expiry, slow) }()
	select {
	case <-slow.started:
	case <-time.After(10 * time.Second):
		close(slow.release)
		t.Fatal("publisher did not start")
	}
	err := cache.Publish(ctx, "scope", "key", expiry, strings.NewReader("winner"))
	close(slow.release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("stale replacement = %v", err)
	}
	var restored bytes.Buffer
	if err := cache.Restore(ctx, "scope", "key", &restored); err != nil || restored.String() != "winner" {
		t.Fatalf("restored %q: %v", restored.String(), err)
	}
}
