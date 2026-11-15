//go:build darwin

package local

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// SZOMB is defined as 5 by Apple's bsd/sys/proc.h. x/sys exposes the typed
// KinfoProc ABI but does not export the process-state constants.
const darwinZombie = 5

func processGroupRunning(pgid int) (bool, error) {
	members, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false, fmt.Errorf("inspect process group %d: %w", pgid, err)
	}
	sawMember := false
	for _, member := range members {
		if int(member.Eproc.Pgid) != pgid {
			continue
		}
		sawMember = true
		if member.Proc.P_stat != darwinZombie {
			return true, nil
		}
	}
	if sawMember {
		return false, nil
	}
	// Empty/inaccessible snapshots must not be mistaken for proof of exit.
	if err := unix.Kill(-pgid, 0); errors.Is(err, syscall.ESRCH) {
		return false, nil
	} else if err != nil && !errors.Is(err, syscall.EPERM) {
		return false, fmt.Errorf("inspect process group %d: %w", pgid, err)
	}
	return true, nil
}

func darwinLeaderZombie(pid int) (bool, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return false, fmt.Errorf("inspect retained leader %d: %w", pid, err)
	}
	if int(info.Proc.P_pid) != pid {
		return false, fmt.Errorf("unexpected retained leader PID %d, want %d", info.Proc.P_pid, pid)
	}
	return info.Proc.P_stat == darwinZombie, nil
}
