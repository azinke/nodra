//go:build !linux && !windows

package artifact

import (
	"context"
	"io"
	"runtime"
	"strings"
	"testing"
)

func TestCopyWorkspaceFileUnsupported(t *testing.T) {
	if _, err := OpenWorkspace(context.Background(), "."); err == nil || !strings.Contains(err.Error(), runtime.GOOS) {
		t.Fatalf("expected unsupported workspace error, got %v", err)
	}
	_, _, err := CopyWorkspaceFile(context.Background(), ".", "file", io.Discard, MaxFileBytes)
	if err == nil || !strings.Contains(err.Error(), runtime.GOOS) {
		t.Fatalf("expected unsupported platform error, got %v", err)
	}
}
