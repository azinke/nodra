package oci

import (
	"context"
	"errors"
	"fmt"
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
	inspectCtx, cancelInspect := context.WithTimeout(ctx, time.Second)
	defer cancelInspect()
	inspect := exec.CommandContext(inspectCtx, runtimePath, "inspect", "--format", "{{.State.Running}}", container)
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

func (backend *Backend) runAttachable(ctx context.Context, command *exec.Cmd, runtimePath string, runtimeEnvironment []string, name, directory string, identity engine.JobIdentity, shellAttached *atomic.Bool, debug *failureShell, output io.Writer) (resultErr error) {
	if backend.attach == nil {
		return command.Run()
	}
	if err := command.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()

	// Inspect can take substantially longer than reading the wrapper status
	// file. Keep completion and failure-pause processing independent of it.
	probeCtx, cancelProbe := context.WithCancel(ctx)
	defer cancelProbe()
	ready := make(chan struct{})
	go waitContainerReady(probeCtx, runtimePath, runtimeEnvironment, name, ready)
	containerReady := false

	var registration *liveattach.Registration
	defer func() {
		if registration != nil {
			if err := registration.Retire(); err != nil {
				resultErr = err
			}
		}
	}()
	var released <-chan struct{}
	var window context.Context
	var statusTicker *time.Ticker
	var pollStatus <-chan time.Time
	if debug != nil {
		statusTicker = time.NewTicker(25 * time.Millisecond)
		defer statusTicker.Stop()
		pollStatus = statusTicker.C
	}
	for {
		select {
		case err := <-done:
			return err
		case <-released:
			_ = debug.release.Close()
			released = nil
			continue
		case <-ready:
			ready = nil
			containerReady = true
			if statusTicker != nil {
				statusTicker.Reset(100 * time.Millisecond)
			}
		case <-pollStatus:
		}
		if ctx.Err() != nil {
			continue
		}
		if pollStatus != nil {
			status, finished := debug.status()
			if finished {
				statusTicker.Stop()
				pollStatus = nil
				// A status record means the wrapper reached its pause.
				// There is no need to wait for an inspect before attaching.
				containerReady = true
				ready = nil
				cancelProbe()
				if status != 0 && debug.wait > 0 {
					var cancelWindow context.CancelFunc
					window, cancelWindow = context.WithTimeout(ctx, debug.wait)
					defer cancelWindow()
					released = window.Done()
				}
				if backend.keepAttachedShell {
					if registration != nil && registration.Seal() {
						if window != nil && output != nil {
							_, _ = fmt.Fprintf(output, "Command failed. Exit the attached shells to continue. The pause expires after %s.\n", debug.wait)
						}
						return waitForAttachedShells(ctx, registration, done, released, debug.release)
					}
					if window == nil {
						_ = debug.release.Close()
						continue
					}
					if registration != nil {
						if err := registration.Retire(); err != nil {
							_ = debug.release.Close()
							<-done
							return err
						}
						registration = nil
					}
				}
				if window != nil {
					failureShellNotice(output, identity.AttemptID(), debug.wait)
				}
			}
		}
		if registration == nil && containerReady {
			// During a failure pause with no retained shells, the first
			// completed debug attachment releases the job as usual.
			releaseOnFailure := debug != nil && (!backend.keepAttachedShell || window != nil)
			registration, _ = backend.attach.RegisterRetainable(ctx, identity, "oci", func(ctx context.Context, shell string, stdin io.Reader, stdout, stderr io.Writer) error {
				shellAttached.Store(true)
				err := attachShell(ctx, runtimePath, runtimeEnvironment, name, directory, shell, stdin, stdout, stderr)
				var exitErr *exec.ExitError
				if releaseOnFailure && (err == nil || errors.As(err, &exitErr)) && debug.failed() {
					_ = debug.release.Close()
				}
				return err
			})
		}
		if registration != nil && window != nil && backend.onFailureShell != nil {
			backend.onFailureShell(window, identity)
		}
	}
}

func waitContainerReady(ctx context.Context, runtimePath string, environment []string, name string, ready chan<- struct{}) {
	delay := 25 * time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if containerRunning(ctx, runtimePath, environment, name) {
				close(ready)
				return
			}
			// A cold image can take minutes. Back off while the runtime is
			// starting the container, with fast detection for warm images.
			delay = min(2*delay, 500*time.Millisecond)
			timer.Reset(delay)
		}
	}
}

func containerRunning(ctx context.Context, runtimePath string, environment []string, name string) bool {
	checkCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	command := exec.CommandContext(checkCtx, runtimePath, "inspect", "--format", "{{.State.Running}}", name)
	command.Env = environment
	command.WaitDelay = cleanupGracePeriod
	output, err := command.Output()
	return err == nil && strings.TrimSpace(string(output)) == "true"
}

// The wrapper's stdin keeps the container running while already accepted
// shells drain. Unexpected container exit and the failure window deadline
// still terminate the attachments through the caller's deferred retirement.
func waitForAttachedShells(ctx context.Context, registration *liveattach.Registration, commandDone <-chan error, deadline <-chan struct{}, release io.Closer) error {
	shellsDone := make(chan struct{})
	go func() {
		_ = registration.Wait()
		close(shellsDone)
	}()
	interrupt := true
	select {
	case err := <-commandDone:
		return errors.Join(err, ctx.Err())
	case <-shellsDone:
		interrupt = false
	case <-ctx.Done():
	case <-deadline:
	}
	_ = release.Close()
	if interrupt {
		_ = registration.Retire()
	}
	// The wrapper can exit normally when cancellation closes its stdin.
	// Preserve the cancellation so Execute reports a job timeout or cancel.
	return errors.Join(<-commandDone, ctx.Err())
}
