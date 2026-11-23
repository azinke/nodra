//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package cli

import (
	"errors"
	"os/exec"
)

func detachProcess(*exec.Cmd) error {
	return errors.New("detached runs are unavailable on this platform")
}
