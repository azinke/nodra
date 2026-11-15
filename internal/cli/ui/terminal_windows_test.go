package ui

import (
	"fmt"
	"testing"

	"golang.org/x/sys/windows"
)

func TestUnsupportedConsoleModeErrors(t *testing.T) {
	for _, test := range []struct {
		err  error
		want bool
	}{
		{windows.ERROR_INVALID_PARAMETER, true},
		{windows.ERROR_NOT_SUPPORTED, true},
		{windows.ERROR_CALL_NOT_IMPLEMENTED, true},
		{windows.ERROR_ACCESS_DENIED, false},
		{windows.ERROR_INVALID_HANDLE, false},
	} {
		if got := unsupportedConsoleMode(fmt.Errorf("set console: %w", test.err)); got != test.want {
			t.Errorf("unsupportedConsoleMode(%v) = %v, want %v", test.err, got, test.want)
		}
	}
}
