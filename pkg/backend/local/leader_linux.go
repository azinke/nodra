//go:build linux

package local

import (
	"errors"
	"fmt"
	"os/exec"

	"golang.org/x/sys/unix"
)

// waitLeaderExit observes the leader's exit without reaping it, keeping its
// process group ID reserved until group cleanup is complete.
func waitLeaderExit(command *exec.Cmd) leaderExit {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, command.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err == nil {
			return leaderExit{}
		}
		if !errors.Is(err, unix.EINTR) {
			// Do not reap here: the unreaped leader keeps the group ID
			// reserved while cleanup still relies on /proc scans.
			return leaderExit{pinErr: fmt.Errorf("observe leader exit: waitid: %w", err)}
		}
	}
}
