package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/liveattach"
)

func waitForFailureShell(ctx context.Context, server *liveattach.Server, identity engine.JobIdentity, handler liveattach.Handler, wait time.Duration, output io.Writer, ready func(context.Context, engine.JobIdentity)) error {
	timeout, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	done := make(chan struct{}, 1)
	retire, err := server.Register(timeout, identity, "local", func(ctx context.Context, shell string, stdin io.Reader, stdout, stderr io.Writer) error {
		err := handler(ctx, shell, stdin, stdout, stderr)
		var exitErr *exec.ExitError
		if err == nil || errors.As(err, &exitErr) || errors.Is(err, liveattach.ErrShellCleanup) {
			select {
			case done <- struct{}{}:
			default:
			}
		}
		return err
	})
	if err != nil {
		return nil
	}
	if output != nil {
		_, _ = fmt.Fprintf(output, "Command failed. Open F3 or nod debug %.8s within %s. Exit the shell to continue.\n", identity.AttemptID(), wait)
	}
	if ready != nil {
		ready(timeout, identity)
	}
	select {
	case <-timeout.Done():
	case <-done:
	}
	return retire()
}
