//go:build !linux && !windows

package artifact

import (
	"context"
	"errors"
	"io"
	"runtime"
)

// Workspace is unavailable where secure workspace traversal is not implemented.
type Workspace struct{}

// OpenWorkspace fails closed on unsupported platforms.
func OpenWorkspace(context.Context, string) (*Workspace, error) {
	return nil, errors.New("secure artifact workspace capture is unsupported on " + runtime.GOOS)
}

func (*Workspace) Close() error { return nil }

// CopyFile fails closed on unsupported platforms.
func (*Workspace) CopyFile(context.Context, string, io.Writer, int64) (int64, [32]byte, error) {
	return 0, [32]byte{}, errors.New("secure artifact workspace capture is unsupported on " + runtime.GOOS)
}

func (*Workspace) capture(context.Context, string, io.Writer, int64) (int64, [32]byte, bool, error) {
	return 0, [32]byte{}, false, errors.New("secure artifact workspace capture is unsupported on " + runtime.GOOS)
}

func (*Workspace) readLink(string) (string, bool, error) {
	return "", false, errors.New("secure artifact workspace capture is unsupported on " + runtime.GOOS)
}

// CopyWorkspaceFile fails closed where secure workspace traversal is not implemented.
func CopyWorkspaceFile(context.Context, string, string, io.Writer, int64) (int64, [32]byte, error) {
	return 0, [32]byte{}, errors.New("secure artifact workspace capture is unsupported on " + runtime.GOOS)
}
