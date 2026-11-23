//go:build !linux && !darwin && !windows

package local

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/liveattach"
)

func RunAttachedCommand(context.Context, string, []string, string, []string, io.Reader, io.Writer, io.Writer) error {
	return errors.New("live shell attachment requires Linux pidfds; safe process identity pinning is unavailable on this platform")
}

func runAttachedCommand(ctx context.Context, path string, args []string, dir string, env []string, stdin io.Reader, stdout, stderr io.Writer, _ bool) error {
	return RunAttachedCommand(ctx, path, args, dir, env, stdin, stdout, stderr)
}

func runProcessAttached(ctx context.Context, path string, args []string, dir string, env []string, output engine.JobOutput, grace time.Duration,
	_ func() *liveattach.Registration, _ bool, _ time.Duration) (int, bool, bool, error) {
	exitCode, interrupted, err := runProcess(ctx, path, args, dir, env, output, grace)
	return exitCode, interrupted, false, err
}
