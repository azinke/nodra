// Package local implements the local process execution backend.
//
// The backend runs commands in the configured workspace with an explicit
// environment made only from Options.Environment, the action's Env values,
// and the invocation's explicitly approved secret environment bindings;
// the backend process environment is never inherited. If PATH is absent from
// both maps, a platform default is used only to locate the executable; the
// process still receives only the explicitly configured environment. Relative
// command directories and executable paths are resolved from the workspace.
// Secrets are injected only after executable lookup and never placed in the
// workflow command, arguments, or backend diagnostics. Call through the engine
// to obtain its shared output redaction; direct backend use does not redact.
//
// # Platform support
//
//   - Linux: native process groups, leader exit observed with
//     waitid(WNOWAIT) and group membership read from /proc.
//   - macOS (Darwin): native process groups, leader exit observed with kqueue
//     EVFILT_PROC/NOTE_EXIT, and group membership and zombie state read with
//     sysctl kern.proc.pgrp / kern.proc.pid. The leader is not reaped until
//     group cleanup completes.
//   - Windows 10 / Windows Server 2016 or later: each command is assigned to a
//     Job Object at creation (process thread attribute job list), so no
//     descendant can escape before assignment. Only native executables are
//     launched; batch scripts need an explicit interpreter such as cmd.exe.
//     Executables are found through the explicit PATH; only the .exe
//     extension is tried (PATHEXT is not used).
//     Environment names are case-insensitive: a job variable replaces a base
//     variable spelled with different case, names differing only by case
//     within one map are rejected, and a leading '=' (for example "=C:") is
//     allowed. Output pipe handles are created inheritable and passed to the
//     command through an explicit handle list; unrelated code in the same
//     process that concurrently spawns children inheriting all handles may
//     also inherit them. The bounded output drain then reports it as an
//     escaped pipe holder. Interactive attachment uses a pseudoconsole and
//     requires Windows 10 version 1809 / Windows Server 2019 or later. Each
//     attached shell has its own Job Object, separate from the command's.
//   - Other systems: New fails rather than offering weaker cleanup.
//
// # Cleanup
//
// Processes started for an attempt must not outlive it. Command cleanup starts
// when the leader exits, the context is cancelled, the action timeout expires,
// or writing output fails. In every case the remaining command processes are asked
// to stop, and those left after GracePeriod (two seconds by default) are
// killed. On Unix the request is SIGTERM to the process group followed by
// SIGKILL. On Windows a CTRL_BREAK event is sent only when the command shares
// the backend's console; otherwise the grace period elapses and the Job
// Object is terminated. Each post-signal wait, and the wait for output to
// drain, is bounded by max(GracePeriod, one second), and the output drain
// starts only after cleanup, so it never cuts the grace period short.
// Background processes a command leaves running are terminated after a normal
// exit. When KeepAttachedShell is set, existing attachments can keep the
// attempt workspace available after command cleanup until the last shell exits
// or the attempt context is canceled.
//
// Output is copied from backend-owned pipes rather than by os/exec, so
// Cmd.WaitDelay is not needed. If a pipe is still open once the owned
// processes are gone, a process that escaped ownership (for example via
// setsid on Unix) holds it; the pipe is closed and Execute fails with an error
// wrapping exec.ErrWaitDelay. Escaped processes are not tracked or
// terminated: this is not a sandbox. Output reaches caller writers in chunks
// of at most 32 KiB with one Write outstanding per stream. A Write blocked for
// longer than max(GracePeriod, one second) fails the attempt and triggers
// cleanup. The blocked Write cannot be interrupted: its goroutine is
// abandoned and exits only when that Write returns.
//
// On Unix the backend reaps only the leader, and only after cleanup, so the
// process group ID stays reserved and cannot be recycled while it is being
// signalled. os.Process.Wait (and so exec.Cmd.Wait) cannot be used to detect
// the exit because it reaps the leader. If the non-reaping wait fails, cleanup
// relies on the group scan alone and Execute fails. Because a scan is not
// atomic, an apparently empty group is confirmed with a group-wide SIGKILL and
// a rescan. Orphaned descendants belong to PID 1 or a subreaper, which may
// never reap them, so zombies count as exited; no subreaper is installed. A
// leader still alive after the SIGKILL bound is reaped later by a goroutine.
//
// # Results
//
// A timed-out action returns exit code 124; parent-context cancellation
// returns an error wrapping the context error. Non-zero exit statuses are
// ordinary JobResults. Output, cleanup and launch failures are errors, never
// normal results. They return the leader's exit code (124 after a timeout)
// when known, and never expose context.Canceled or context.DeadlineExceeded,
// even when a caller writer returned one, so callers cannot mistake them for a
// plain cancellation. The backend does not retry commands.
package local
