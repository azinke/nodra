//go:build !linux

package runnerpool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
)

const filesystemSupported = false

type stateDir struct{}

func unsupported() error {
	return fmt.Errorf("durable runner pool storage is not supported on %s: %w", runtime.GOOS, errors.ErrUnsupported)
}

func openStateDir(string) (*stateDir, error)                  { return nil, unsupported() }
func (*stateDir) openExisting(string, bool) (*os.File, error) { return nil, unsupported() }
func (*stateDir) createFile(string) (*os.File, error)         { return nil, unsupported() }
func (*stateDir) openLock(string) (*os.File, error)           { return nil, unsupported() }
func (*stateDir) hasOwnerFiles(context.Context) (bool, error) { return false, unsupported() }
func (*stateDir) removeOwned(string, os.FileInfo) error       { return unsupported() }
func (*stateDir) rename(string, string, os.FileInfo) error    { return unsupported() }
func (*stateDir) stat() (os.FileInfo, error)                  { return nil, unsupported() }
func (*stateDir) sync() error                                 { return unsupported() }
func (*stateDir) syncAncestors() error                        { return unsupported() }
func (*stateDir) close() error                                { return unsupported() }
