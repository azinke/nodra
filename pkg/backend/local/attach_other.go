//go:build !linux

package local

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/azinke/nodra/pkg/engine"
)

func RunAttachedCommand(context.Context, string, []string, string, []string, io.Reader, io.Writer, io.Writer) error {
	return errors.New("live shell attachment requires Linux pidfds; safe process identity pinning is unavailable on this platform")
}

func runAttachedCommand(ctx context.Context, path string, args []string, dir string, env []string, stdin io.Reader, stdout, stderr io.Writer, _ bool) error {
	return RunAttachedCommand(ctx, path, args, dir, env, stdin, stdout, stderr)
}

func runProcessAttached(ctx context.Context, path string, args []string, dir string, env []string, output engine.JobOutput, grace time.Duration, onStart func() (func() error, error)) (int, bool, error) {
	return runProcess(ctx, path, args, dir, env, output, grace)
}
