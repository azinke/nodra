//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package privatefs

import (
	"errors"
	"fmt"
	"os"
	"runtime"
)

// Check reports that privacy cannot be verified on this platform. The error
// matches errors.ErrUnsupported.
func Check(*os.File, bool) error {
	return fmt.Errorf("private storage is not supported on %s%w", runtime.GOOS, unsupported{})
}

type unsupported struct{}

func (unsupported) Error() string { return "" }
func (unsupported) Unwrap() error { return errors.ErrUnsupported }
