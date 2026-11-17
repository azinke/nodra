package cli

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestRunnerConfigurationRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runners.yaml")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRunners(dir, path); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("FIFO configuration error = %v", err)
	}
}
