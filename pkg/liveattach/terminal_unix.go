//go:build linux || darwin

package liveattach

import (
	"io"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"
)

func inputSize(reader io.Reader, _ io.Writer) Size {
	file, ok := reader.(*os.File)
	if !ok {
		return Size{}
	}
	var width, height int
	err := withUnixFileDescriptor(file, func(fd int) error {
		var err error
		width, height, err = term.GetSize(fd)
		return err
	})
	if err != nil || width < 1 || height < 1 || width > 65535 || height > 65535 {
		return Size{}
	}
	return Size{Rows: uint16(height), Columns: uint16(width)}
}

func watchResize(reader io.Reader, output io.Writer, resized func(Size)) func() {
	if !inputSize(reader, output).valid() {
		return func() {}
	}
	signals, done := make(chan os.Signal, 1), make(chan struct{})
	signal.Notify(signals, syscall.SIGWINCH)
	go func() {
		for {
			select {
			case <-signals:
				if size := inputSize(reader, output); size.valid() {
					resized(size)
				}
			case <-done:
				return
			}
		}
	}()
	return func() { signal.Stop(signals); close(done) }
}
