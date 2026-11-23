package ui

import (
	"testing"
	"unsafe"
)

func TestWindowsShellViewerKeys(t *testing.T) {
	if size := unsafe.Sizeof(viewerConsoleRecord{}); size != 20 {
		t.Fatalf("INPUT_RECORD size = %d, want 20", size)
	}
	viewer := &logViewer{}
	press := func(record viewerConsoleRecord) {
		t.Helper()
		var buf [8]byte
		for _, key := range buf[:record.copyKey(buf[:])] {
			viewer.key(key)
		}
	}
	press(viewerConsoleRecord{eventType: viewerKeyEvent, virtualKey: viewerVKF3})
	if viewer.shellKey {
		t.Fatal("releasing F3 opened a shell")
	}
	press(viewerConsoleRecord{eventType: viewerKeyEvent, keyDown: 1, virtualKey: viewerVKF2})
	if !viewer.Active() {
		t.Fatal("F2 did not open logs")
	}
	press(viewerConsoleRecord{eventType: viewerKeyEvent, keyDown: 1, virtualKey: viewerVKF3})
	if !viewer.shellKey {
		t.Fatal("F3 did not request a shell")
	}
	press(viewerConsoleRecord{eventType: viewerKeyEvent, keyDown: 1, character: 'q'})
	if viewer.Active() {
		t.Fatal("q did not close logs")
	}
	press(viewerConsoleRecord{eventType: viewerKeyEvent, keyDown: 1, character: 3})
	if !viewer.Interrupted() {
		t.Fatal("Ctrl+C did not request cancellation")
	}
}
