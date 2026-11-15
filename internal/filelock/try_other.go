//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package filelock

import (
	"fmt"
	"os"
)

func Try(*os.File) (bool, error) {
	return false, fmt.Errorf("file leases are not supported on this platform")
}

func Shared(file *os.File) (bool, error) { return Try(file) }
