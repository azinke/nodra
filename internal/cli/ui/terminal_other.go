//go:build !windows

package ui

import "io"

func setupTerminal(io.Writer) (bool, func() error, error) {
	return true, nil, nil
}
