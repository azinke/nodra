// Package fsroot writes files beneath an os.Root without escaping it.
package fsroot

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ValidName reports whether name is a clean, relative, slash-separated path
// naming an entry beneath a root: no empty, "." or ".." elements, no leading
// slash, no backslash and no NUL.
func ValidName(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\\x00")
}

// WriteFile creates name beneath root with mode, streaming its content from
// write. Missing parent directories are created one component at a time with
// mode 0755; a parent that exists as anything but a directory is an error. An
// existing non-directory entry at name is replaced. The new file is removed if
// write fails, so partial content is never left under name.
func WriteFile(root *os.Root, name string, mode fs.FileMode, write func(io.Writer) error) (resultErr error) {
	return writeFile(root, name, mode, write, true)
}

// CreateFile is like WriteFile but fails if the destination already exists.
func CreateFile(root *os.Root, name string, mode fs.FileMode, write func(io.Writer) error) error {
	return writeFile(root, name, mode, write, false)
}

func writeFile(root *os.Root, name string, mode fs.FileMode, write func(io.Writer) error, replace bool) (resultErr error) {
	if root == nil || write == nil {
		return errors.New("write file requires a root and a writer")
	}
	if !ValidName(name) {
		return fmt.Errorf("invalid file name %q", name)
	}
	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		if err := mkdir(root, filepath.FromSlash(strings.Join(parts[:i], "/"))); err != nil {
			return err
		}
	}
	native := filepath.FromSlash(name)
	if info, err := root.Lstat(native); err == nil {
		if !replace {
			return fmt.Errorf("destination %q already exists: %w", name, fs.ErrExist)
		}
		if info.IsDir() {
			return fmt.Errorf("cannot replace directory %q with a file", name)
		}
		if err := root.Remove(native); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := root.OpenFile(native, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode.Perm())
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, file.Close())
		if resultErr != nil {
			_ = root.Remove(native)
		}
	}()
	// Apply the exact mode regardless of the process umask.
	if err := file.Chmod(mode.Perm()); err != nil {
		return err
	}
	return write(file)
}

func mkdir(root *os.Root, name string) error {
	err := root.Mkdir(name, 0o755)
	if err == nil || !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("path component %q exists and is not a directory", filepath.ToSlash(name))
	}
	return nil
}
