package filelock

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func Try(file *os.File) (bool, error) {
	return try(file, windows.LOCKFILE_EXCLUSIVE_LOCK)
}

func Shared(file *os.File) (bool, error) {
	return try(file, 0)
}

func try(file *os.File, flags uint32) (bool, error) {
	var overlapped windows.Overlapped
	err := windows.LockFileEx(windows.Handle(file.Fd()), flags|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}
