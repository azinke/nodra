//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package filelock

import (
	"fmt"
	"runtime"
)

func Acquire(string, string) (func() error, error) {
	return nil, fmt.Errorf("cross-process configuration locking is not supported on %s", runtime.GOOS)
}

func AcquireInDirectory(string, string) (func() error, error) {
	return nil, fmt.Errorf("cross-process configuration locking is not supported on %s", runtime.GOOS)
}
