//go:build linux

package local

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestParseProcStatHandlesParenthesesInCommand(t *testing.T) {
	state, group, ok := parseProcStat([]byte("42 (a) b) (c) S 1 77 77 0"))
	if !ok || state != 'S' || group != 77 {
		t.Fatalf("parseProcStat = %q %d %v", state, group, ok)
	}
}

func TestExplicitEmptyPathSearchesWorkingDirectory(t *testing.T) {
	workDir := t.TempDir()
	tool := filepath.Join(workDir, "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := findExecutable("tool", map[string]string{"PATH": ""}, workDir)
	if err != nil || got != tool {
		t.Fatalf("findExecutable = %q, %v; want %q", got, err, tool)
	}
	if _, err := findExecutable("tool", map[string]string{"PATH": "/nonexistent"}, workDir); err == nil {
		t.Fatal("non-empty PATH without the working directory found the tool")
	}
}

// processDead reports whether pid is gone or an orphaned zombie, without
// waiting. detail describes a live process.
func processDead(pid int) (bool, string, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if errors.Is(err, os.ErrNotExist) {
		return true, "", nil
	}
	if err != nil {
		return false, "", err
	}
	state, _, ok := parseProcStat(data)
	if !ok {
		return false, "", fmt.Errorf("parse /proc/%d/stat: %q", pid, data)
	}
	return state == 'Z', string(data), nil
}
