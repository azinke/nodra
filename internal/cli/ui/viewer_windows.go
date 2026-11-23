package ui

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

var readViewerConsoleInput = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleInputW")

const (
	viewerKeyEvent = 1
	viewerVKF2     = 0x71
	viewerVKF3     = 0x72
	viewerVKUp     = 0x26
	viewerVKDown   = 0x28
	viewerVKHome   = 0x24
	viewerVKEnd    = 0x23
	viewerVKPageUp = 0x21
	viewerVKPageDn = 0x22
)

// INPUT_RECORD as returned by ReadConsoleInputW. The event union is laid out
// as a KEY_EVENT_RECORD because the viewer ignores non-key events.
type viewerConsoleRecord struct {
	eventType   uint16
	_           uint16
	keyDown     int32
	repeatCount uint16
	virtualKey  uint16
	_           uint16 // virtual scan code
	character   uint16
	_           uint32 // control-key state
}

func viewerPlatformSupported() error { return nil }

func viewerMakeRaw(fd int) (*term.State, error) {
	state, err := term.GetState(fd)
	if err != nil {
		return nil, err
	}
	handle := windows.Handle(fd)
	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return nil, err
	}
	// Read key records while the viewer owns the console. The attached
	// shell later enables virtual-terminal input for full shell interaction.
	mode &^= windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT |
		windows.ENABLE_VIRTUAL_TERMINAL_INPUT | windows.ENABLE_QUICK_EDIT_MODE | windows.ENABLE_MOUSE_INPUT
	mode |= windows.ENABLE_EXTENDED_FLAGS
	if err := windows.SetConsoleMode(handle, mode); err != nil {
		return nil, err
	}
	return state, nil
}

func viewerReadInput(fd int, p []byte) (int, error) {
	handle := windows.Handle(fd)
	for range 64 {
		status, err := windows.WaitForSingleObject(handle, 0)
		if err != nil || status == uint32(windows.WAIT_TIMEOUT) {
			return 0, err
		}
		if status != windows.WAIT_OBJECT_0 {
			return 0, fmt.Errorf("unexpected viewer console wait status %#x", status)
		}
		var record viewerConsoleRecord
		var read uint32
		// Read exactly one event. If it opens a shell, the viewer must not
		// consume the keystrokes already queued behind it.
		result, _, err := readViewerConsoleInput.Call(uintptr(handle), uintptr(unsafe.Pointer(&record)), 1, uintptr(unsafe.Pointer(&read)))
		if result == 0 {
			return 0, err
		}
		if read == 1 {
			if n := record.copyKey(p); n > 0 {
				return n, nil
			}
		}
	}
	return 0, nil
}

func (record viewerConsoleRecord) copyKey(p []byte) int {
	if record.eventType != viewerKeyEvent || record.keyDown == 0 {
		return 0
	}
	switch record.virtualKey {
	case viewerVKF2:
		return copy(p, "\x1bOQ")
	case viewerVKF3:
		return copy(p, "\x1bOR")
	case viewerVKUp:
		return copy(p, "\x1b[A")
	case viewerVKDown:
		return copy(p, "\x1b[B")
	case viewerVKHome:
		return copy(p, "\x1b[H")
	case viewerVKEnd:
		return copy(p, "\x1b[F")
	case viewerVKPageUp:
		return copy(p, "\x1b[5~")
	case viewerVKPageDn:
		return copy(p, "\x1b[6~")
	}
	if record.character > 0 && record.character < 0x80 {
		p[0] = byte(record.character)
		return 1
	}
	return 0
}
