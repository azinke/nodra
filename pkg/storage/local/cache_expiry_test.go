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

type advanceReader struct {
	reader  io.Reader
	advance func()
}

func (r advanceReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.advance()
	return n, err
}

func TestCacheExpiryCheckedAtFinalPublication(t *testing.T) {
	for _, update := range []bool{false, true} {
		t.Run(map[bool]string{false: "create", true: "update"}[update], func(t *testing.T) {
			store := testStore(t)
			cache, err := storage.NewCache(store)
			if err != nil {
				t.Fatal(err)
			}

			expiry := time.Now().Add(time.Hour)
			if update {
				if err := cache.Publish(context.Background(), "project", "key", expiry, strings.NewReader("old")); err != nil {
					t.Fatal(err)
				}
			}
			advanced := false
			checks := 0
			store.now = func() time.Time {
				if !advanced {
					return expiry.Add(-time.Minute)
				}
				checks++
				if update && checks == 1 {
					return expiry.Add(-time.Minute)
				}
				return expiry.Add(time.Second)
			}
			source := advanceReader{reader: strings.NewReader("late"), advance: func() { advanced = true }}
			err = cache.Publish(context.Background(), "project", "key", expiry, source)
			if !errors.Is(err, storage.ErrCacheExpired) {
				t.Fatalf("late publication = %v", err)
			}
			if update && checks != 2 {
				t.Fatalf("update did not reach final expiry check: %d checks", checks)
			}
			store.now = time.Now
			var output strings.Builder
			err = cache.Restore(context.Background(), "project", "key", &output)
			if update {
				if err != nil || output.String() != "old" {
					t.Fatalf("expired update changed cache: %q, %v", output.String(), err)
				}
			} else if !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("expired creation became visible: %v", err)
			}
		})
	}
}
