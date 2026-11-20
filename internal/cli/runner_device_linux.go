//go:build linux

package cli

import (
	"fmt"
	"os"
	"syscall"
)

func hardwareDeviceKey(info os.FileInfo) (string, error) {
	if info.Mode()&os.ModeDevice == 0 {
		return "", nil
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("cannot determine device identity for %s", info.Name())
	}
	kind := "block"
	if info.Mode()&os.ModeCharDevice != 0 {
		kind = "char"
	}
	return fmt.Sprintf("device-number:%s:%d", kind, stat.Rdev), nil
}
