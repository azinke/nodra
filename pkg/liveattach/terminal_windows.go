package liveattach

import (
	"io"
	"os"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

func inputSize(_ io.Reader, output io.Writer) Size {
	// GetConsoleScreenBufferInfo requires the output handle on Windows.
	file, ok := output.(interface{ Fd() uintptr })
	if !ok {
		return Size{}
	}
	var width, height int
	var err error
	if outputFile, ok := output.(*os.File); ok {
		err = withWindowsFileHandle(outputFile, func(handle windows.Handle) error {
			width, height, err = term.GetSize(int(handle))
			return err
		})
	} else {
		width, height, err = term.GetSize(int(file.Fd()))
	}
	if err != nil || width < 1 || height < 1 || width > 32767 || height > 32767 {
		return Size{}
	}
	return Size{Rows: uint16(height), Columns: uint16(width)}
}

func watchResize(input io.Reader, output io.Writer, resized func(Size)) func() {
	size := inputSize(input, output)
	if !size.valid() {
		return func() {}
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if current := inputSize(input, output); current.valid() && current != size {
					size = current
					resized(current)
				}
			case <-stop:
				return
			}
		}
	}()
	return func() { close(stop); <-done }
}
