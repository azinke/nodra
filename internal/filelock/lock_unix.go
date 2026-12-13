//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package filelock

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func Acquire(dir, name string) (func() error, error) {
	return acquire(dir, name, true)
}

// AcquireInDirectory locks a private file without changing its trusted parent.
func AcquireInDirectory(dir, name string) (func() error, error) {
	return acquire(dir, name, false)
}

func acquire(dir, name string, privateDirectory bool) (func() error, error) {
	directory, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(directory)
	var info unix.Stat_t
	if err := unix.Fstat(directory, &info); err != nil {
		return nil, err
	}
	if privateDirectory {
		if info.Uid != uint32(os.Geteuid()) {
			return nil, fmt.Errorf("configuration directory must be owned by the current user")
		}
		if err := unix.Fchmod(directory, 0700); err != nil {
			return nil, fmt.Errorf("secure configuration directory: %w", err)
		}
	}
	fd, err := unix.Openat(directory, name, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, fmt.Errorf("open private lock file: %w", err)
	}
	locked := false
	defer func() {
		if !locked {
			unix.Close(fd)
		}
	}()
	if err := unix.Fstat(fd, &info); err != nil {
		return nil, err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG || info.Nlink != 1 || info.Uid != uint32(os.Geteuid()) {
		return nil, fmt.Errorf("lock file must be a regular, single-link file owned by the current user")
	}
	if err := unix.Fchmod(fd, 0600); err != nil {
		return nil, fmt.Errorf("secure lock file: %w", err)
	}
	for {
		err = unix.Flock(fd, unix.LOCK_EX)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("acquire exclusive lock: %w", err)
	}
	locked = true
	return func() error {
		// Closing releases the kernel lock, including on process death. Never
		// unlink the file: waiters must continue to lock the same inode.
		if err := unix.Close(fd); err != nil {
			return fmt.Errorf("release user configuration lock: %w", err)
		}
		return nil
	}, nil
}
