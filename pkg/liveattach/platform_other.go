//go:build !linux && !darwin

package liveattach

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
)

func platformError() error {
	return errors.New("live shell attachment is supported only on Linux with pidfd process identity pinning")
}

func checkPrivate(string, bool) error                          { return platformError() }
func sameUser(net.Conn) error                                  { return platformError() }
func inputSize(io.Reader) Size                                 { return Size{} }
func watchResize(io.Reader, func(Size)) func()                 { return func() {} }
func copyFileInput(context.Context, io.Writer, *os.File) error { return platformError() }
func inputIsTerminal(io.Reader) bool                           { return false }
