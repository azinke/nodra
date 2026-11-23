package cli

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

func detachProcess(command *exec.Cmd) error {
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
	return nil
}
