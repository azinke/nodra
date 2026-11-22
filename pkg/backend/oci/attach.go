package oci

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/azinke/nodra/pkg/backend/local"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/liveattach"
)

// Every attachment creates a fresh runtime exec and controlling PTY. Exec
// inherits the job container's original environment, including approved secret
// bindings, without serializing values or adding them to process arguments.
//
// Disconnect ends only the host runtime client. Container-side processes may
// continue until the job ends; no environment-marker or PID scan can reliably
// clean an arbitrary exec tree. Execute's mandatory force-removal of the job
// container is the lifetime boundary, before ownership/artifact/secret cleanup.
func attachShell(ctx context.Context, runtimePath string, runtimeEnvironment []string, container, directory, shell string, stdin io.Reader, stdout, stderr io.Writer) error {
	// Probe the requested executable itself; images may have bash or another
	// interactive shell without any /bin/sh. Probe output is discarded.
	probeCtx, cancelProbe := context.WithTimeout(ctx, 3*time.Second)
	defer cancelProbe()
	check := exec.CommandContext(probeCtx, runtimePath, "exec", container, shell, "-c", "exit 0")
	check.Env = runtimeEnvironment
	check.WaitDelay = cleanupGracePeriod
	if err := check.Run(); err != nil {
		return liveattach.ErrShellStart
	}
	args := []string{"exec", "--interactive", "--tty", "--workdir", directory, container, shell, "-i"}
	err := local.RunAttachedCommand(ctx, runtimePath, args, "", runtimeEnvironment, stdin, stdout, stderr)
	if err != nil || ctx.Err() != nil {
		return err
	}
	// Container exit can close the exec's PTY before the foreground runtime
	// client reports completion and retires this registration.
	inspect := exec.CommandContext(ctx, runtimePath, "inspect", "--format", "{{.State.Running}}", container)
	inspect.Env = runtimeEnvironment
	inspect.WaitDelay = cleanupGracePeriod
	status, inspectErr := inspect.CombinedOutput()
	message := strings.ToLower(string(status))
	if inspectErr == nil && strings.TrimSpace(string(status)) == "false" ||
		strings.Contains(message, "no such container") || strings.Contains(message, "no such object") {
		return liveattach.ErrAttemptFinished
	}
	return nil
}

func (backend *Backend) runAttachable(ctx context.Context, command *exec.Cmd, runtimePath string, runtimeEnvironment []string, name, directory string, identity engine.JobIdentity, shellAttached *atomic.Bool, debug *failureShell, output io.Writer) error {
	if backend.attach == nil {
		return command.Run()
	}
	if err := command.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	var retire func() error
	notified := false
	var released <-chan struct{}
	var window context.Context
	var cancelWindow context.CancelFunc
	defer func() {
		if cancelWindow != nil {
			cancelWindow()
		}
	}()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			if retire != nil {
				if retireErr := retire(); retireErr != nil {
					return retireErr
				}
			}
			return err
		case <-released:
			_ = debug.release.Close()
			released = nil
		case <-ticker.C:
			if ctx.Err() != nil {
				continue
			}
			if debug != nil && debug.failed() && window == nil {
				failureShellNotice(output, identity.AttemptID(), debug.wait)
				window, cancelWindow = context.WithTimeout(ctx, debug.wait)
				released = window.Done()
			}
			if retire != nil {
				if window != nil && !notified {
					notified = true
					if backend.onFailureShell != nil {
						backend.onFailureShell(window, identity)
					}
				}
				if debug == nil || window != nil {
					ticker.Stop()
				}
				continue
			}
			checkCtx, cancel := context.WithTimeout(ctx, time.Second)
			inspect := exec.CommandContext(checkCtx, runtimePath, "inspect", "--format", "{{.State.Running}}", name)
			inspect.Env = runtimeEnvironment
			inspect.WaitDelay = cleanupGracePeriod
			status, err := inspect.Output()
			cancel()
			if err != nil || strings.TrimSpace(string(status)) != "true" {
				continue
			}
			retire, _ = backend.attach.Register(ctx, identity, "oci", func(ctx context.Context, shell string, stdin io.Reader, stdout, stderr io.Writer) error {
				shellAttached.Store(true)
				err := attachShell(ctx, runtimePath, runtimeEnvironment, name, directory, shell, stdin, stdout, stderr)
				var exitErr *exec.ExitError
				if debug != nil && (err == nil || errors.As(err, &exitErr)) && debug.failed() {
					_ = debug.release.Close()
				}
				return err
			})
			if debug == nil {
				ticker.Stop()
			} else {
				ticker.Reset(100 * time.Millisecond)
			}
		}

	}
}
