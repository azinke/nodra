//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !windows

package ui

import (
	"errors"

	"golang.org/x/term"
)

func viewerPlatformSupported() error {
	return errors.New("interactive log viewer is not supported on this platform")
}

func viewerReadInput(int, []byte) (int, error) {
	return 0, viewerPlatformSupported()
}

func viewerMakeRaw(int) (*term.State, error) {
	return nil, viewerPlatformSupported()
}
