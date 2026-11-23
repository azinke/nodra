//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package ui

import (
	"errors"
	"io"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func viewerPlatformSupported() error { return nil }

func viewerMakeRaw(fd int) (*term.State, error) {
	flags, err := viewerOutputFlags(fd)
	if err != nil {
		return nil, err
	}
	state, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	if err := viewerSetOutputFlags(fd, flags); err != nil {
		return nil, errors.Join(err, term.Restore(fd, state))
	}
	return state, nil
}

func viewerReadInput(fd int, p []byte) (int, error) {
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(poll, 0)
	if errors.Is(err, unix.EINTR) {
		return 0, nil
	}
	if err != nil || n == 0 {
		return 0, err
	}
	if poll[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
		return 0, errors.New("viewer terminal poll failed")
	}
	if poll[0].Revents&(unix.POLLIN|unix.POLLHUP) == 0 {
		return 0, nil
	}
	// Stop at the exact end of the F3 sequence so the shell can read any
	// following keystrokes from the terminal itself.
	n, err = unix.Read(fd, p[:1])
	if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
		return 0, nil
	}
	if n == 0 && err == nil {
		return 0, io.EOF
	}
	return n, err
}
