package liveattach

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

var cancelSynchronousIO = windows.NewLazySystemDLL("kernel32.dll").NewProc("CancelSynchronousIo")

func inputIsTerminal(reader io.Reader) bool {
	file, ok := reader.(*os.File)
	if !ok {
		return false
	}
	var terminal bool
	_ = withWindowsFileHandle(file, func(handle windows.Handle) error {
		terminal = windowsConsole(handle)
		return nil
	})
	return terminal
}

func windowsConsole(handle windows.Handle) bool {
	var mode uint32
	return windows.GetConsoleMode(handle, &mode) == nil
}

// Control keeps the handle valid without making File.Fd change the runtime's
// I/O completion settings on the caller's original file.
func withWindowsFileHandle(file *os.File, fn func(windows.Handle) error) error {
	raw, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var controlErr error
	err = raw.Control(func(handle uintptr) { controlErr = fn(windows.Handle(handle)) })
	return errors.Join(err, controlErr)
}

func copyFileInput(ctx context.Context, writer io.Writer, file *os.File) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	process := windows.CurrentProcess()
	var handle windows.Handle
	if err := withWindowsFileHandle(file, func(original windows.Handle) error {
		return windows.DuplicateHandle(process, original, process, &handle, 0, false, windows.DUPLICATE_SAME_ACCESS)
	}); err != nil {
		return fmt.Errorf("duplicate shell input: %w", err)
	}
	// Keep the read on one OS thread. Console reads are synchronous and a
	// canceled attachment must return without waiting for the next keystroke.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	thread, err := windows.OpenThread(windows.THREAD_TERMINATE, false, windows.GetCurrentThreadId())
	if err != nil {
		windows.CloseHandle(handle)
		return fmt.Errorf("open shell input thread: %w", err)
	}
	defer windows.CloseHandle(thread)
	var read func([]byte) (int, error)
	if terminal, _ := ctx.Value(inputTerminalKey{}).(bool); terminal || windowsConsole(handle) {
		defer windows.CloseHandle(handle)
		console := consoleInput{handle: handle}
		read = console.Read
	} else {
		input := os.NewFile(uintptr(handle), file.Name())
		defer input.Close()
		read = input.Read
	}
	done, canceled := make(chan struct{}), make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(canceled)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			// The first call can race with the start of the read. Retry until
			// the worker has finished. Issue cancellation on the handle used
			// by this worker while leaving the caller's handle open.
			_, _, _ = cancelSynchronousIO.Call(uintptr(thread))
			_ = windows.CancelIoEx(handle, nil)
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	})
	defer func() {
		close(done)
		if !stop() {
			<-canceled
		}
	}()

	var buffer [4096]byte
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := read(buffer[:])
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if n > 0 {
			if _, writeErr := writer.Write(buffer[:n]); writeErr != nil {
				return writeErr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type consoleInput struct {
	handle  windows.Handle
	pending []byte
	high    uint16
}

// ReadConsole supplies UTF-16 virtual-terminal input. Read it directly so
// that Ctrl+Z is forwarded as a keystroke instead of interpreted as file EOF.
func (input *consoleInput) Read(buffer []byte) (int, error) {
	for len(input.pending) == 0 {
		var units [1024]uint16
		start := 0
		if input.high != 0 {
			units[0] = input.high
			input.high = 0
			start = 1
		}
		var count uint32
		if err := windows.ReadConsole(input.handle, &units[start], uint32(len(units)-start), &count, nil); err != nil {
			return 0, err
		}
		if count == 0 {
			return 0, errors.New("live attachment console disconnected")
		}
		end := start + int(count)
		if last := units[end-1]; last >= 0xd800 && last <= 0xdbff {
			input.high = last
			end--
		}
		input.pending = []byte(string(utf16.Decode(units[:end])))
	}
	n := copy(buffer, input.pending)
	input.pending = input.pending[n:]
	return n, nil
}
