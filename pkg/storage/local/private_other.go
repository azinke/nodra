//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package local

import (
	"fmt"
	"os"
	"runtime"
)

func privateFile(*os.File, bool) error {
	return fmt.Errorf("private storage is not supported on %s", runtime.GOOS)
}
