//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package privatefs

import (
	"fmt"
	"os"
	"syscall"
)

// Check verifies that file is owned by the current user, is not accessible to
// others, and is a directory or a single-link regular file as requested.
func Check(file *os.File, directory bool) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("storage paths must be owned by the current user")
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("storage path %s is not private; remove group/other permissions", file.Name())
	}
	if directory != info.IsDir() || !directory && (!info.Mode().IsRegular() || stat.Nlink != 1) {
		return fmt.Errorf("storage path must be a directory or a regular single-link file")
	}
	return nil
}
