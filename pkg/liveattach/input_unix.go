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
	return ok && term.IsTerminal(int(file.Fd()))
}

func copyFileInput(ctx context.Context, writer io.Writer, file *os.File) error {
	// Poll before each read instead of blocking os.File.Read. Do not close,
	// duplicate, or change the blocking flags of the caller's terminal.
	fd := int(file.Fd())
	knownTerminal, _ := ctx.Value(inputTerminalKey{}).(bool)
	terminal := knownTerminal || term.IsTerminal(fd)
	buffer := make([]byte, 4096)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, 25)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			continue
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
		n, err = unix.Read(fd, buffer)
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
			continue
		}
		if err != nil {
			return err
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
