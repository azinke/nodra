//go:build linux

package local

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// processGroupRunning reports whether the group has a member that is not a
// zombie. Orphaned zombies belong to their new parent (PID 1 or a subreaper)
// and cannot be reaped by this backend, so they count as exited.
func processGroupRunning(pgid int) (bool, error) {
	if err := syscall.Kill(-pgid, 0); errors.Is(err, syscall.ESRCH) {
		return false, nil
	} else if err != nil && !errors.Is(err, syscall.EPERM) {
		return false, err
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}
	sawMember := false
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue // The process exited while scanning.
		}
		if err != nil {
			return false, err
		}
		state, group, ok := parseProcStat(data)
		if !ok || group != pgid {
			continue
		}
		sawMember = true
		if state != 'Z' && state != 'X' {
			return true, nil
		}
	}
	// kill reported live members; if none are visible (for example with
	// hidepid), they cannot be proven dead, so treat the group as running.
	return !sawMember, nil
}

// parseProcStat parses fields after the last ')' because comm may contain
// spaces or parentheses.
func parseProcStat(data []byte) (byte, int, bool) {
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return 0, 0, false
	}
	fields := bytes.Fields(data[end+1:])
	if len(fields) < 3 || len(fields[0]) != 1 {
		return 0, 0, false
	}
	group, err := strconv.Atoi(string(fields[2]))
	if err != nil {
		return 0, 0, false
	}
	return fields[0][0], group, true
}
