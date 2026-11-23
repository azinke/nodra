//go:build !linux && !darwin && !windows

package local

import (
	"context"
	"strings"
	"testing"
)

func TestUnsupportedAttachedCommandNeverStartsProcess(t *testing.T) {
	err := RunAttachedCommand(context.Background(), "/nonexistent", nil, "", nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "pidfd") {
		t.Fatalf("expected explicit process-pinning support error, got %v", err)
	}
}
