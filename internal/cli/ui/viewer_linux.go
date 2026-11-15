//go:build linux

package ui

import "golang.org/x/sys/unix"

func viewerOutputFlags(fd int) (bool, error) {
	state, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return false, err
	}
	return state.Oflag&unix.OPOST != 0, nil
}

func viewerSetOutputFlags(fd int, enabled bool) error {
	state, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return err
	}
	if enabled {
		state.Oflag |= unix.OPOST
	} else {
		state.Oflag &^= unix.OPOST
	}
	return unix.IoctlSetTermios(fd, unix.TCSETS, state)
}
