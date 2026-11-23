//go:build !linux && !darwin && !windows

package liveattach

import (
	"context"
	"strings"
	"testing"
)

func TestUnsupportedPlatformRejectsAttachment(t *testing.T) {
	assertUnsupported := func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "pidfd") {
			t.Fatalf("expected explicit process-pinning support error, got %v", err)
		}
	}
	_, err := NewServer("")
	assertUnsupported(err)
	_, err = DefaultDirectory()
	assertUnsupported(err)
	_, err = List(context.Background(), "")
	assertUnsupported(err)
	assertUnsupported(Attach(context.Background(), "", "0123", "", nil, nil, nil))
}
