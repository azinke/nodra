package ui

import (
	"errors"
	"io"
)

// PrepareShellOutput enables terminal escape processing for an interactive
// shell. The caller restores the previous output mode after detaching.
func PrepareShellOutput(output io.Writer) (func() error, error) {
	ok, restore, err := setupTerminal(output)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("the console does not support virtual terminal output")
	}
	return restore, nil
}

// enableTerminalMode returns a restoration function only when it changed the mode.
func enableTerminalMode(
	get func() (uint32, error),
	set func(uint32) error,
	unsupported func(error) bool,
	vtBit uint32,
) (bool, func() error, error) {
	mode, err := get()
	if err != nil {
		return false, nil, err
	}
	if mode&vtBit == vtBit {
		return true, nil, nil
	}
	if err := set(mode | vtBit); err != nil {
		if unsupported(err) {
			return false, nil, nil
		}
		return false, nil, err
	}
	return true, func() error { return set(mode) }, nil
}
