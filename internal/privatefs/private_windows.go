package privatefs

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Check verifies that file is owned by the current token's default owner,
// access is restricted to the token user, and file is a directory or a
// single-link regular file as requested.
func Check(file *os.File, directory bool) error {
	handle := windows.Handle(file.Fd())
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(directory != (info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0)) ||
		(!directory && info.NumberOfLinks != 1) {
		return fmt.Errorf("storage paths must not be reparse points or hard links")
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	tokenOwner, err := WindowsTokenOwner(token)
	if err != nil {
		return err
	}
	current, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := current.Owner()
	if err != nil {
		return err
	}
	if !owner.Equals(tokenOwner) {
		return fmt.Errorf("storage paths must be owned by the current user")
	}
	dacl, err := WindowsPrivateDACL(user.User.Sid, true)
	if err != nil {
		return err
	}
	// Named security operations can reopen a read-only Go handle with WRITE_DAC.
	return windows.SetNamedSecurityInfo(file.Name(), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil)
}

// WindowsPrivateDACL grants access only to the token user, optionally inherited
// by children. OWNER RIGHTS suppresses the implicit owner WRITE_DAC
// grant when the token's default owner is a group.
func WindowsPrivateDACL(user *windows.SID, inherit bool) (*windows.ACL, error) {
	flags := ""
	if inherit {
		flags = "OICI"
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;" + flags + ";FA;;;" + user.String() + ")(A;" + flags + ";0x0;;;OW)")
	if err != nil {
		return nil, err
	}
	dacl, _, err := descriptor.DACL()
	return dacl, err
}

// WindowsTokenOwner returns the default owner SID Windows assigns to files
// created under token. It can differ from the token's user SID.
func WindowsTokenOwner(token windows.Token) (*windows.SID, error) {
	var size uint32
	err := windows.GetTokenInformation(token, windows.TokenOwner, nil, 0, &size)
	if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return nil, err
	}
	wordSize := uint32(unsafe.Sizeof(uintptr(0)))
	if size < wordSize {
		return nil, fmt.Errorf("process token owner information is too short")
	}
	buffer := make([]uintptr, (size+wordSize-1)/wordSize)
	var returned uint32
	err = windows.GetTokenInformation(token, windows.TokenOwner,
		(*byte)(unsafe.Pointer(&buffer[0])), size, &returned)
	if err != nil {
		return nil, err
	}
	if returned < wordSize || returned > size {
		return nil, fmt.Errorf("process token owner information has an unexpected length")
	}
	owner := (*struct{ Owner *windows.SID })(unsafe.Pointer(&buffer[0])).Owner
	if owner == nil || !owner.IsValid() {
		return nil, fmt.Errorf("process token owner SID is invalid")
	}
	copy, err := owner.Copy()
	runtime.KeepAlive(buffer)
	if err != nil {
		return nil, fmt.Errorf("copy process token owner SID: %w", err)
	}
	return copy, nil
}
