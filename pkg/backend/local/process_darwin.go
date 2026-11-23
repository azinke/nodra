//go:build darwin

package local

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/liveattach"
)

// The leader is never reaped while this hook can still signal its group.
var signalGroup = func(pgid int, signal syscall.Signal) error {
	return syscall.Kill(-pgid, signal)
}

type darwinProcessRun struct {
	command    *exec.Cmd
	pgid       int
	watch      *darwinLeaderWatch
	observeErr error
	inspectErr error
}

func runProcess(ctx context.Context, path string, args []string, dir string, environment []string, output engine.JobOutput, grace time.Duration) (int, bool, error) {
	exitCode, interrupted, _, err := runProcessAttached(ctx, path, args, dir, environment, output, grace, nil, false, 0)
	return exitCode, interrupted, err
}

func runProcessAttached(ctx context.Context, path string, args []string, dir string, environment []string, output engine.JobOutput, grace time.Duration,
	onStart func() *liveattach.Registration, keepAttachedShell bool, failureShellWait time.Duration) (int, bool, bool, error) {
	if ctx.Err() != nil {
		return 0, true, false, nil
	}
	pipes, err := newOutputPipes(output)
	if err != nil {
		return 0, false, false, fmt.Errorf("create output pipes: %w", err)
	}
	command := exec.Command(path, args...)
	command.Dir = dir
	command.Env = environment
	command.Stdout = pipes.stdoutWriter
	command.Stderr = pipes.stderrWriter
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	startErr := command.Start()
	pipes.closeWriters()
	if startErr != nil {
		pipes.closeReaders()
		return 0, false, false, fmt.Errorf("start %q: %w", path, startErr)
	}
	bound := cleanupBound(grace)
	pipes.startCopying(bound)
	watch, observeErr := newDarwinLeaderWatch(command.Process.Pid)
	defer watch.close()
	run := &darwinProcessRun{command: command, pgid: command.Process.Pid, watch: watch, observeErr: observeErr}
	var attachment *liveattach.Registration
	if onStart != nil && observeErr == nil {
		attachment = onStart()
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	interrupted := false
	finished := false
wait:
	for {
		exited, err := watch.poll()
		if err != nil {
			run.observeErr = errors.Join(run.observeErr, err)
		}
		if exited || run.observeErr != nil {
			finished = exited && run.observeErr == nil
			break
		}
		select {
		case <-ctx.Done():
			interrupted = true
			break wait
		case <-pipes.failed:
			break wait
		case <-ticker.C:
		}
	}
	ticker.Stop()
	shells := beginProcessAttachmentCleanup(attachment, keepAttachedShell && finished)
	cleanupErr := run.terminateGroup(grace, bound)
	drainErr := pipes.drain(bound)
	// No more group signals are allowed after this point: Wait releases the
	// retained PID, and the group ID may immediately be recycled.
	exitCode, reapErr := run.reap(bound)
	infraErr := errors.Join(run.observeErr, cleanupErr, drainErr, reapErr)
	shellInterrupted, infraErr := shells.finish(ctx, exitCode, failureShellWait, output.Stderr, infraErr)
	return exitCode, interrupted || shellInterrupted, shells.retained, infraErr
}

func (run *darwinProcessRun) drained() bool {
	exited, err := run.watch.poll()
	if err != nil {
		run.observeErr = errors.Join(run.observeErr, err)
	}
	if !exited {
		return false
	}
	drained, err := darwinGroupDrained(run.pgid, inspectProcessGroup)
	if err != nil {
		run.inspectErr = err
		return false
	}
	return drained
}

func (run *darwinProcessRun) terminateGroup(grace, bound time.Duration) error {
	if run.drained() {
		return run.inspectErr
	}
	termErr := run.signal(syscall.SIGTERM)
	if run.waitDrained(time.Now().Add(grace), false) {
		return errors.Join(termErr, run.inspectErr)
	}
	killErr := run.signal(syscall.SIGKILL)
	if run.waitDrained(time.Now().Add(bound), true) {
		return errors.Join(termErr, killErr, run.inspectErr)
	}
	return errors.Join(fmt.Errorf("process group %d still has running members after SIGKILL", run.pgid), termErr, killErr, run.inspectErr)
}

func (run *darwinProcessRun) waitDrained(deadline time.Time, resendKill bool) bool {
	for {
		if run.drained() {
			return true
		}
		if resendKill {
			if err := run.signal(syscall.SIGKILL); err != nil {
				run.inspectErr = err
			}
		}
		if remaining := time.Until(deadline); remaining <= 0 {
			return false
		} else {
			time.Sleep(min(remaining, 5*time.Millisecond))
		}
	}
}

func (run *darwinProcessRun) signal(signal syscall.Signal) error {
	err := signalProcessGroup(run.pgid, signal)
	return confirmDarwinSignalError(run.pgid, err, darwinLeaderZombie, inspectProcessGroup)
}

func darwinGroupDrained(pgid int, inspect func(int) (darwinGroupState, error)) (bool, error) {
	// A retained leader pins the process-group ID; require repeated snapshots
	// showing only zombies rather than signaling a group that is already dead.
	for range 2 {
		state, err := inspect(pgid)
		if err != nil {
			return false, err
		}
		if state != darwinGroupZombies {
			return false, nil
		}
	}
	return true, nil
}

func confirmDarwinSignalError(pgid int, err error, leaderZombie func(int) (bool, error), inspect func(int) (darwinGroupState, error)) error {
	if !errors.Is(err, syscall.EPERM) {
		return err
	}
	zombie, inspectErr := leaderZombie(pgid)
	if inspectErr != nil || !zombie {
		return errors.Join(err, inspectErr)
	}
	drained, inspectErr := darwinGroupDrained(pgid, inspect)
	if inspectErr != nil || !drained {
		return errors.Join(err, inspectErr)
	}
	return nil
}

func (run *darwinProcessRun) reap(bound time.Duration) (int, error) {
	reaped := make(chan error, 1)
	go func() { reaped <- run.command.Wait() }()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case err := <-reaped:
		return exitCodeFromWait(err)
	case <-timer.C:
		return 0, fmt.Errorf("retained leader %d did not exit within %s after cleanup", run.pgid, bound)
	}
}

func signalProcessGroup(pgid int, signal syscall.Signal) error {
	if pgid <= 1 {
		return fmt.Errorf("refuse invalid process group %d", pgid)
	}
	err := signalGroup(pgid, signal)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("send %v to process group %d: %w", signal, pgid, err)
	}
	return nil
}
