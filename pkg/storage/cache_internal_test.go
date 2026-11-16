package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestCacheStreamBoundsAndFragmentedWrites(t *testing.T) {
	for _, test := range []struct {
		data string
		err  error
	}{
		{"abc", nil},
		{"abcd", ErrCacheTooLarge},
	} {
		reader := &cacheReader{ctx: context.Background(), source: strings.NewReader(test.data), remaining: 3}
		_, err := io.Copy(io.Discard, reader)
		if !errors.Is(err, test.err) {
			t.Fatalf("read %q: %v", test.data, err)
		}
	}
	var result bytes.Buffer
	writer := &cacheWriter{ctx: context.Background(), destination: &result, remaining: 3}
	for _, part := range [][]byte{[]byte("a"), []byte("bc")} {
		if _, err := writer.Write(part); err != nil {
			t.Fatal(err)
		}
	}
	if result.String() != "abc" {
		t.Fatalf("restore = %q", result.String())
	}
	if _, err := writer.Write([]byte("d")); !errors.Is(err, ErrCacheTooLarge) {
		t.Fatalf("oversized replay = %v", err)
	}
}
