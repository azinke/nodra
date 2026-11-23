//go:build linux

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

// leaderExit reports that the group leader exited. When reaped is false the
// leader is still an unreaped zombie, which pins its PID and process group ID
// so later group signals cannot reach a recycled group.
type leaderExit struct {
	reaped bool
	err    error
	// pinErr reports that the leader's exit could not be observed. The leader
	// is then left unreaped (keeping the group ID reserved) and cleanup relies
	// on /proc scans alone; the attempt fails as an infrastructure error.
	pinErr error
}

// signalGroup is replaceable so tests can force cleanup failures.
var signalGroup = func(pgid int, signal syscall.Signal) error {
	return syscall.Kill(-pgid, signal)
}

type processRun struct {
	command     *exec.Cmd
	pgid        int
	exited      chan leaderExit
	leaderDone  bool
	leaderState leaderExit
	inspectErr  error
}

func runProcess(ctx context.Context, path string, args []string, dir string, environment []string, output engine.JobOutput, grace time.Duration) (int, bool, error) {
	exitCode, interrupted, _, err := runProcessAttached(ctx, path, args, dir, environment, output, grace, nil, false, 0)
	return exitCode, interrupted, err
}

func runProcessAttached(ctx context.Context, path string, args []string, dir string, environment []string, output engine.JobOutput, grace time.Duration,
	onStart func() *liveattach.Registration, keepAttachedShell bool, failureShellWait time.Duration) (exitCode int, interrupted, retainedShell bool, err error) {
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
	// Backend-owned *os.File pipes keep os/exec from copying output itself, so
	// Wait never blocks on descendants that inherited the pipes and
	// Cmd.WaitDelay is unnecessary.
	command.Stdout = pipes.stdoutWriter
	command.Stderr = pipes.stderrWriter
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	startErr := command.Start()
	pipes.closeWriters()
	if startErr != nil {
		pipes.closeReaders()
		return 0, false, false, fmt.Errorf("start %q: %w", path, startErr)
	}
	pipes.startCopying(cleanupBound(grace))

	bound := cleanupBound(grace)
	run := &processRun{command: command, pgid: command.Process.Pid, exited: make(chan leaderExit, 1)}
	go func() { run.exited <- waitLeaderExit(command) }()
	var attachment *liveattach.Registration
	if onStart != nil {
		attachment = onStart()
	}

	finished := false
	select {
	case state := <-run.exited:
		run.leaderDone, run.leaderState = true, state
		finished = state.pinErr == nil
	case <-ctx.Done():
		interrupted = true
	case <-pipes.failed:
	}
	shells := beginProcessAttachmentCleanup(attachment, keepAttachedShell && finished)

	// Attempt-owned processes must not outlive the attempt, whether it ended
	// normally, through cancellation or timeout, or through an output failure.
	cleanupErr := run.terminateGroup(grace, bound)
	drainErr := pipes.drain(bound)
	reapErr := run.reap(bound)
	// Copy failures, including the one that ended the wait above, are
	// reported by drain.
	infraErr := errors.Join(run.leaderState.pinErr, cleanupErr, reapErr, drainErr)
	if reapErr == nil {
		var waitErr error
		exitCode, waitErr = exitCodeFromWait(run.leaderState.err)
		infraErr = errors.Join(infraErr, waitErr)
	}
	shellInterrupted, infraErr := shells.finish(ctx, exitCode, failureShellWait, output.Stderr, infraErr)
	if interrupted || shellInterrupted {
		return 0, true, shells.retained, infraErr
	}
	return exitCode, false, shells.retained, infraErr
}

func (run *processRun) terminateGroup(grace, bound time.Duration) error {
	if run.drained() {
		return nil
	}
	termErr := signalProcessGroup(run.pgid, syscall.SIGTERM)
	if run.waitDrained(time.Now().Add(grace), false) {
		return termErr
	}
	killErr := signalProcessGroup(run.pgid, syscall.SIGKILL)
	if run.waitDrained(time.Now().Add(bound), true) {
		return errors.Join(termErr, killErr)
	}
	return errors.Join(fmt.Errorf("process group %d still has running members after SIGKILL", run.pgid), run.inspectErr, termErr, killErr)
}

func (run *processRun) pollLeader() {
	if run.leaderDone {
		return
	}
	select {
	case state := <-run.exited:
		run.leaderDone, run.leaderState = true, state
	default:
	}
}

// drained reports whether the leader exited and no group member still runs.
// A /proc scan is a non-atomic snapshot, so a member forked during the scan
// could be missed; an empty scan is therefore confirmed by a group-wide
// SIGKILL, which only zombies and such missed members can receive (the
// unreaped leader keeps the group ID reserved), followed by a rescan.
func (run *processRun) drained() bool {
	run.pollLeader()
	if !run.leaderDone {
		return false
	}
	running, err := processGroupRunning(run.pgid)
	if err != nil {
		run.inspectErr = err
		return false
	}
	if running {
		return false
	}
	if err := signalProcessGroup(run.pgid, syscall.SIGKILL); err != nil {
		run.inspectErr = err
		return false
	}
	running, err = processGroupRunning(run.pgid)
	if err != nil {
		run.inspectErr = err
		return false
	}
	return !running
}

func (run *processRun) waitDrained(deadline time.Time, resendKill bool) bool {
	for {
		if run.drained() {
			return true
		}
		if resendKill {
			// Catches members forked while an earlier SIGKILL was delivered.
			_ = signalProcessGroup(run.pgid, syscall.SIGKILL)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		timer := time.NewTimer(min(remaining, 5*time.Millisecond))
		select {
		case state := <-run.exited:
			run.leaderDone, run.leaderState = true, state
			timer.Stop()
		case <-timer.C:
		}
	}
}

// reap collects the leader's exit status once group cleanup has finished. If
// the leader outlives the bound, reaping is handed to a goroutine so a late
// exit does not leave a zombie behind.
func (run *processRun) reap(bound time.Duration) error {
	if !run.leaderDone {
		timer := time.NewTimer(bound)
		defer timer.Stop()
		select {
		case state := <-run.exited:
			run.leaderDone, run.leaderState = true, state
		case <-timer.C:
			go func() {
				if state := <-run.exited; !state.reaped {
					_ = run.command.Wait()
				}
			}()
			return fmt.Errorf("process %d did not exit within %s of SIGKILL", run.pgid, bound)
		}
	}
	if run.leaderState.reaped {
		return nil
	}
	if run.leaderState.pinErr == nil {
		// The leader is a zombie, so Wait returns immediately.
		run.leaderState = leaderExit{reaped: true, err: run.command.Wait()}
		return nil
	}
	// The leader's exit was never observed; bound the reaping wait.
	reaped := make(chan error, 1)
	go func() { reaped <- run.command.Wait() }()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case err := <-reaped:
		run.leaderState = leaderExit{reaped: true, err: err, pinErr: run.leaderState.pinErr}
		return nil
	case <-timer.C:
		return fmt.Errorf("process %d was not reaped within %s of cleanup", run.pgid, bound)
	}
}

func signalProcessGroup(pgid int, signal syscall.Signal) error {
	err := signalGroup(pgid, signal)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("send %v to process group %d: %w", signal, pgid, err)
	}
	return nil
}
