//go:build unix

package oci

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

var errForeign = errors.New("foreign owner")

// foreignOwned reports whether workspace contains entries not owned by the
// current user.
func foreignOwned(workspace string) bool {
	uid := os.Getuid()
	err := filepath.WalkDir(workspace, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != uid {
			return errForeign
		}
		return nil
	})
	return errors.Is(err, errForeign) || errors.Is(err, fs.ErrPermission)
}
