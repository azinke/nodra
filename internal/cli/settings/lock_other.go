//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package settings

import (
	"fmt"
	"runtime"
)

func acquireConfigLock(string) (func() error, error) {
	return nil, fmt.Errorf("cross-process configuration locking is not supported on %s", runtime.GOOS)
}
