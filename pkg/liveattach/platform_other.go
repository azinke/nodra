//go:build !linux && !darwin && !windows

package liveattach

import (
	"context"
	"errors"
	"io"
	"os"
)

func platformError() error {
	return errors.New("live shell attachment requires Linux with pidfd support, macOS, or Windows with ConPTY")
}

func inputSize(io.Reader, io.Writer) Size                      { return Size{} }
func watchResize(io.Reader, io.Writer, func(Size)) func()      { return func() {} }
func copyFileInput(context.Context, io.Writer, *os.File) error { return platformError() }
func inputIsTerminal(io.Reader) bool                           { return false }
