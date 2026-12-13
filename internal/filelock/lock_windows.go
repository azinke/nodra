package filelock

import (
	"fmt"
	"path/filepath"

	"github.com/azinke/nodra/internal/privatefs"
	"golang.org/x/sys/windows"
)

func Acquire(dir, name string) (func() error, error) {
	return acquire(dir, name, true)
}

// AcquireInDirectory locks a private file without changing its trusted parent.
func AcquireInDirectory(dir, name string) (func() error, error) {
	return acquire(dir, name, false)
}

func acquire(dir, name string, privateDirectory bool) (func() error, error) {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("identify current user: %w", err)
	}
	tokenOwner, err := privatefs.WindowsTokenOwner(token)
	if err != nil {
		return nil, fmt.Errorf("identify current token's default owner: %w", err)
	}
	dacl, err := privatefs.WindowsPrivateDACL(user.User.Sid, false)
	if err != nil {
		return nil, fmt.Errorf("create private security descriptor: %w", err)
	}
	openPrivate := func(path string, flags, disposition uint32) (windows.Handle, error) {
		name, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return windows.InvalidHandle, err
		}
		handle, err := windows.CreateFile(name,
			windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL|windows.WRITE_DAC,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, disposition,
			flags|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err != nil {
			return windows.InvalidHandle, err
		}
		success := false
		defer func() {
			if !success {
				windows.CloseHandle(handle)
			}
		}()
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
			return windows.InvalidHandle, err
		}
		if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return windows.InvalidHandle, fmt.Errorf("configuration directory and lock file must not be reparse points")
		}
		if flags&windows.FILE_FLAG_BACKUP_SEMANTICS == 0 &&
			(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 || info.NumberOfLinks != 1) {
			return windows.InvalidHandle, fmt.Errorf("lock file must be a regular, single-link file")
		}
		current, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
		if err != nil {
			return windows.InvalidHandle, err
		}
		owner, _, err := current.Owner()
		if err != nil {
			return windows.InvalidHandle, err
		}
		if !owner.Equals(user.User.Sid) && !owner.Equals(tokenOwner) {
			return windows.InvalidHandle, fmt.Errorf("%s must be owned by the current user or token's default owner", path)
		}
		if err := windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
			nil, nil, dacl, nil); err != nil {
			return windows.InvalidHandle, fmt.Errorf("secure private configuration path: %w", err)
		}
		success = true
		return handle, nil
	}
	var directory windows.Handle
	if privateDirectory {
		directory, err = openPrivate(dir, windows.FILE_FLAG_BACKUP_SEMANTICS, windows.OPEN_EXISTING)
	} else {
		var name *uint16
		name, err = windows.UTF16PtrFromString(dir)
		if err == nil {
			directory, err = windows.CreateFile(name, windows.GENERIC_READ,
				windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
				nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		}
		if err == nil {
			var info windows.ByHandleFileInformation
			err = windows.GetFileInformationByHandle(directory, &info)
			if err == nil && (info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
				info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0) {
				err = fmt.Errorf("configuration directory must not be a reparse point")
			}
			if err != nil {
				windows.CloseHandle(directory)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	lock, err := openPrivate(filepath.Join(dir, name), windows.FILE_ATTRIBUTE_NORMAL, windows.OPEN_ALWAYS)
	if err != nil {
		windows.CloseHandle(directory)
		return nil, err
	}
	var overlapped windows.Overlapped
	if err := windows.LockFileEx(lock, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &overlapped); err != nil {
		windows.CloseHandle(lock)
		windows.CloseHandle(directory)
		return nil, fmt.Errorf("acquire exclusive lock: %w", err)
	}
	return func() error {
		lockErr := windows.CloseHandle(lock)
		dirErr := windows.CloseHandle(directory)
		if lockErr != nil {
			return fmt.Errorf("release user configuration lock: %w", lockErr)
		}
		if dirErr != nil {
			return fmt.Errorf("close user configuration directory: %w", dirErr)
		}
		return nil
	}, nil
}
