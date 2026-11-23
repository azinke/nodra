package ui

import (
	"errors"
	"fmt"
	"io"

	"golang.org/x/sys/windows"
)

func setupTerminal(writer io.Writer) (bool, func() error, error) {
	file, ok := writer.(interface{ Fd() uintptr })
	if !ok {
		return true, nil, nil
	}
	handle := windows.Handle(file.Fd())
	get := func() (uint32, error) {
		var mode uint32
		if err := windows.GetConsoleMode(handle, &mode); err != nil {
			return 0, fmt.Errorf("get console mode: %w", err)
		}
		return mode, nil
	}
	set := func(mode uint32) error {
		if err := windows.SetConsoleMode(handle, mode); err != nil {
			return fmt.Errorf("set console mode: %w", err)
		}
		return nil
	}
	return enableTerminalMode(get, set, unsupportedConsoleMode, windows.ENABLE_PROCESSED_OUTPUT|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
}

func unsupportedConsoleMode(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER) ||
		errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_CALL_NOT_IMPLEMENTED)
}
