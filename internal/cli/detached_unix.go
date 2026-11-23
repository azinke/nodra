//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package cli

import (
	"os/exec"
	"syscall"
)

func detachProcess(command *exec.Cmd) error {
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return nil
}
