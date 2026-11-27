package filelock

import (
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsAcquireProtectsDefaultOwnedPaths(t *testing.T) {
	dir := t.TempDir()
	const lockName = ".lock"
	unlock, err := Acquire(dir, lockName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unlock(); err != nil {
			t.Error(err)
		}
	})
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, filepath.Join(dir, lockName)} {
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		control, _, err := sd.Control()
		if err != nil {
			t.Fatal(err)
		}
		dacl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		if control&windows.SE_DACL_PROTECTED == 0 || dacl == nil || dacl.AceCount != 2 {
			t.Fatalf("%s: expected a protected DACL granting access only to the token user", path)
		}
		var userAccess, noImplicitOwnerAccess bool
		for i := uint32(0); i < uint32(dacl.AceCount); i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if err := windows.GetAce(dacl, i, &ace); err != nil {
				t.Fatal(err)
			}
			if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
				t.Fatalf("%s: unexpected ACE type %d", path, ace.Header.AceType)
			}
			sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			userAccess = userAccess || sid.Equals(user.User.Sid) && ace.Mask&windows.WRITE_DAC != 0
			noImplicitOwnerAccess = noImplicitOwnerAccess || sid.IsWellKnown(windows.WinCreatorOwnerRightsSid) && ace.Mask == 0
		}
		if !userAccess || !noImplicitOwnerAccess {
			t.Fatalf("%s: token user must retain WRITE_DAC without granting it to a group owner", path)
		}
	}
}
