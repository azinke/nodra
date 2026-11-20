//go:build linux

package runnerpool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/azinke/nodra/internal/privatefs"
	"golang.org/x/sys/unix"
)

const filesystemSupported = true

type stateDir struct {
	file      *os.File
	ancestors []*os.File
	path      string
}

func openStateDir(path string) (*stateDir, error) {
	if !filepath.IsAbs(path) || filepath.Dir(path) == path {
		return nil, errors.New("invalid runner pool root")
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open filesystem root: %w", err)
	}
	current := os.NewFile(uintptr(fd), "/")
	directories := []*os.File{current}
	fail := func(err error) (*stateDir, error) {
		return nil, errors.Join(err, closeDirectories(directories))
	}
	components := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, component := range components {
		if err := checkAncestor(current); err != nil {
			return fail(err)
		}
		childPath := filepath.Join(current.Name(), component)
		childFD, openErr := unix.Openat(int(current.Fd()), component,
			unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		created := false
		if errors.Is(openErr, unix.ENOENT) {
			mkdirErr := unix.Mkdirat(int(current.Fd()), component, 0700)
			if mkdirErr == nil {
				created = true
			} else if !errors.Is(mkdirErr, unix.EEXIST) {
				return fail(fmt.Errorf("create directory %s: %w", childPath, mkdirErr))
			}
			childFD, openErr = unix.Openat(int(current.Fd()), component,
				unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		if openErr != nil {
			return fail(fmt.Errorf("open directory %s without following symlinks: %w", childPath, openErr))
		}
		child := os.NewFile(uintptr(childFD), childPath)
		directories = append(directories, child)
		if created || i == len(components)-1 {
			if err := privatefs.Check(child, true); err != nil {
				return fail(fmt.Errorf("unsafe directory %s: %w", childPath, err))
			}
		} else if err := checkAncestor(child); err != nil {
			return fail(err)
		}
		if created {
			if err := child.Chmod(0700); err != nil {
				return fail(fmt.Errorf("secure new directory %s: %w", childPath, err))
			}
		}
		current = child
	}
	return &stateDir{file: current, ancestors: directories[:len(directories)-1], path: path}, nil
}

func checkAncestor(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat ancestor directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || stat.Uid != 0 && stat.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("ancestor directory %s must be owned by the current user or root", file.Name())
	}
	if info.Mode().Perm()&0022 != 0 && info.Mode()&os.ModeSticky == 0 {
		return fmt.Errorf("ancestor directory %s is writable by others without the sticky bit", file.Name())
	}
	return nil
}

func (dir *stateDir) openExisting(name string, writable bool) (*os.File, error) {
	flags := unix.O_RDONLY
	if writable {
		flags = unix.O_RDWR
	}
	fd, err := unix.Openat(int(dir.file.Fd()), name,
		flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), filepath.Join(dir.path, name))
	if err := privatefs.Check(file, false); err != nil {
		return nil, errors.Join(fmt.Errorf("unsafe private file %s: %w", name, err), closeFile(file, "private file"))
	}
	return file, nil
}

func (dir *stateDir) createFile(name string) (*os.File, error) {
	fd, err := unix.Openat(int(dir.file.Fd()), name,
		unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), filepath.Join(dir.path, name))
	if err := privatefs.Check(file, false); err != nil {
		return nil, errors.Join(fmt.Errorf("unsafe new private file %s: %w", name, err), closeFile(file, "private file"))
	}
	if err := file.Chmod(0600); err != nil {
		return nil, errors.Join(fmt.Errorf("secure new private file %s: %w", name, err), closeFile(file, "private file"))
	}
	return file, nil
}

func (dir *stateDir) openLock(name string) (*os.File, error) {
	for {
		file, err := dir.openExisting(name, true)
		if !errors.Is(err, os.ErrNotExist) {
			return file, err
		}
		file, err = dir.createFile(name)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return file, err
	}
}

func (dir *stateDir) hasOwnerFiles(ctx context.Context) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		names, err := dir.file.Readdirnames(128)
		for _, name := range names {
			if strings.HasPrefix(name, ownerPrefix) && strings.HasSuffix(name, ownerSuffix) {
				return true, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read state directory: %w", err)
		}
	}
}

func (dir *stateDir) checkFileIdentity(name string, expected os.FileInfo) error {
	if expected == nil {
		return fmt.Errorf("missing identity for %s", name)
	}
	file, err := dir.openExisting(name, false)
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}
	actual, statErr := file.Stat()
	if err := errors.Join(statErr, closeFile(file, "private file")); err != nil {
		return err
	}
	if !os.SameFile(actual, expected) {
		return fmt.Errorf("private file %s changed during transaction", name)
	}
	return nil
}

func (dir *stateDir) removeOwned(name string, expected os.FileInfo) error {
	if err := dir.checkFileIdentity(name, expected); err != nil {
		return fmt.Errorf("refuse to remove ledger staging file: %w", err)
	}
	if err := unix.Unlinkat(int(dir.file.Fd()), name, 0); err != nil {
		return fmt.Errorf("remove ledger staging file: %w", err)
	}
	return nil
}

func (dir *stateDir) rename(oldName, newName string, expected os.FileInfo) error {
	if err := dir.checkFileIdentity(oldName, expected); err != nil {
		return err
	}
	return unix.Renameat(int(dir.file.Fd()), oldName, int(dir.file.Fd()), newName)
}

func (dir *stateDir) stat() (os.FileInfo, error) {
	info, err := dir.file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat state directory: %w", err)
	}
	return info, nil
}

func (dir *stateDir) sync() error {
	if err := dir.file.Sync(); err != nil {
		return fmt.Errorf("sync state directory: %w", err)
	}
	return nil
}

func (dir *stateDir) syncAncestors() error {
	for _, ancestor := range dir.ancestors {
		if err := ancestor.Sync(); err != nil {
			return fmt.Errorf("sync ancestor directory %s: %w", ancestor.Name(), err)
		}
	}
	return nil
}

func closeDirectories(directories []*os.File) error {
	var err error
	for i := len(directories) - 1; i >= 0; i-- {
		err = errors.Join(err, closeFile(directories[i], "state or ancestor directory"))
	}
	return err
}

func (dir *stateDir) close() error {
	return errors.Join(closeFile(dir.file, "state directory"), closeDirectories(dir.ancestors))
}
