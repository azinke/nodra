//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package filelock

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// Try leases an open file until it is closed, without waiting for another holder.
func Try(file *os.File) (bool, error) {
	return try(file, unix.LOCK_EX)
}

func Shared(file *os.File) (bool, error) {
	return try(file, unix.LOCK_SH)
}

func try(file *os.File, mode int) (bool, error) {
	err := unix.Flock(int(file.Fd()), mode|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return false, nil
	}
	return err == nil, err
}
