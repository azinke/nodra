//go:build linux || darwin

package liveattach

import (
	"context"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func inputIsTerminal(reader io.Reader) bool {
	file, ok := reader.(*os.File)
	if !ok {
		return false
	}
	terminal := false
	_ = withUnixFileDescriptor(file, func(fd int) error {
		terminal = term.IsTerminal(fd)
		return nil
	})
	return terminal
}

func withUnixFileDescriptor(file *os.File, fn func(int) error) error {
	raw, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var controlErr error
	err = raw.Control(func(fd uintptr) { controlErr = fn(int(fd)) })
	return errors.Join(err, controlErr)
}

func copyFileInput(ctx context.Context, writer io.Writer, file *os.File) error {
	// Poll before each read instead of blocking os.File.Read. Do not close,
	// duplicate, or change the blocking flags of the caller's terminal.
	knownTerminal, _ := ctx.Value(inputTerminalKey{}).(bool)
	terminal := knownTerminal || inputIsTerminal(file)
	buffer := make([]byte, 4096)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		var n int
		ready := false
		err := withUnixFileDescriptor(file, func(fd int) error {
			fds := [1]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			polled, err := unix.Poll(fds[:], 25)
			if err != nil || polled == 0 {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if fds[0].Revents&unix.POLLNVAL != 0 {
				return errors.New("live attachment stdin is closed")
			}
			if terminal && fds[0].Revents&(unix.POLLHUP|unix.POLLERR) != 0 {
				return errors.New("live attachment terminal disconnected")
			}
			ready = true
			n, err = unix.Read(fd, buffer)
			return err
		})
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
			continue
		}
		if err != nil {
			return err
		}
		if !ready {
			continue
		}
		if n == 0 {
			if terminal {
				return errors.New("live attachment terminal disconnected")
			}
			return nil
		}
		if _, err := writer.Write(buffer[:n]); err != nil {
			return err
		}
	}
}
