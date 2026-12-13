package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
)

// PrepareExecution makes an attempt's materialized inputs accessible to
// container users while preserving regular files' executable status.
func (w *workspace) PrepareExecution(ctx context.Context) (resultErr error) {
	if runtime.GOOS == "windows" {
		return nil
	}
	root, err := os.OpenRoot(w.path)
	if err != nil {
		return fmt.Errorf("open attempt workspace: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	return fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		if !mode.IsRegular() && !mode.IsDir() {
			return nil
		}
		writable := mode | 0666
		if mode.IsDir() || mode.Perm()&0111 != 0 {
			writable |= 0111
		}
		if writable == mode {
			return nil
		}
		if mode.IsRegular() && hasMultipleLinks(info) {
			return fmt.Errorf("refuse to change permissions of hard-linked workspace file %q", name)
		}
		if err := root.Chmod(name, writable); err != nil {
			return fmt.Errorf("set workspace permissions for %q: %w", name, err)
		}
		return nil
	})
}
