package privatefs

import (
	"errors"
	"os"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Run with go test -v to observe ownership without changing it or any DACL.
func TestWindowsTempDirectoryOwnership(t *testing.T) {
	directory, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	descriptor, err := windows.GetSecurityInfo(windows.Handle(directory.Fd()),
		windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("query temporary directory ownership: %v", err)
	}
	owner, _, err := descriptor.Owner()
	if err != nil {
		t.Fatalf("read temporary directory owner: %v", err)
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatalf("query process token user: %v", err)
	}
	var size uint32
	err = windows.GetTokenInformation(token, windows.TokenOwner, nil, 0, &size)
	if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		t.Fatalf("size process token owner information: %v", err)
	}
	wordSize := uint32(unsafe.Sizeof(uintptr(0)))
	if size < wordSize {
		t.Fatal("process token owner information is too short")
	}
	// TOKEN_OWNER contains a pointer into the returned buffer. Align the buffer
	// and keep it alive through the comparisons rather than returning that pointer.
	buffer := make([]uintptr, (size+wordSize-1)/wordSize)
	var returned uint32
	err = windows.GetTokenInformation(token, windows.TokenOwner,
		(*byte)(unsafe.Pointer(&buffer[0])), size, &returned)
	if err != nil {
		t.Fatalf("query process token owner: %v", err)
	}
	if returned < wordSize || returned > size {
		t.Fatal("process token owner information has an unexpected length")
	}
	tokenOwner := (*struct{ Owner *windows.SID })(unsafe.Pointer(&buffer[0])).Owner
	if owner == nil || !owner.IsValid() ||
		user.User.Sid == nil || !user.User.Sid.IsValid() ||
		tokenOwner == nil || !tokenOwner.IsValid() {
		t.Fatal("ownership diagnostic requires valid directory, token user, and token owner SIDs")
	}
	var elevated uint32
	err = windows.GetTokenInformation(token, windows.TokenElevation,
		(*byte)(unsafe.Pointer(&elevated)), uint32(unsafe.Sizeof(elevated)), &returned)
	if err != nil {
		t.Fatalf("query process token elevation: %v", err)
	}
	if returned != uint32(unsafe.Sizeof(elevated)) {
		t.Fatal("process token elevation information has an unexpected length")
	}
	t.Logf("owner_matches_token_user=%t owner_matches_token_owner=%t token_owner_matches_token_user=%t token_elevated=%t",
		owner.Equals(user.User.Sid), owner.Equals(tokenOwner),
		tokenOwner.Equals(user.User.Sid), elevated != 0)
	runtime.KeepAlive(buffer)
}
