//go:build linux || darwin

package local

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/secretfiles"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestExecuteExposesFileSecretPathAndReadsSecretContent(t *testing.T) {
	value, err := secret.NewValue([]byte("private-token"))
	if err != nil {
		t.Fatal(err)
	}
	files, err := secretfiles.New(map[string]secret.Value{"TOKEN": value}, []string{"TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()

	backend, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	job := workflow.Job{
		ID: "file-secret", SecretFiles: []string{"TOKEN"},
		Action: workflow.Command{Path: "/bin/sh", Args: []string{"-c", `cat "$TOKEN"`}},
	}
	result, err := backend.Execute(context.Background(), engine.JobInvocation{
		Job: job, SecretFilePaths: files.Paths(),
	}, engine.JobOutput{Stdout: &stdout})
	if err != nil || result.ExitCode != 0 || stdout.String() != "private-token" {
		t.Fatalf("file secret execution = %#v, %v, output %q", result, err, stdout.String())
	}
}

func TestExecuteUsesWorkspaceAndOnlyConfiguredEnvironment(t *testing.T) {
	backend, err := New(Options{Environment: map[string]string{"BASE": "base"}})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	job := workflow.Job{ID: "env", Action: workflow.Command{
		Path: "/usr/bin/env",
		Dir:  ".",
		Env:  map[string]string{"BASE": "action", "ONLY": "explicit"},
	}}
	result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: &stdout})
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 0 {
		t.Fatalf("exit code = %d, want 0", result.ExitCode)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if got, want := strings.Join(lines, "\n"), "BASE=action\nONLY=explicit"; got != want {
		t.Fatalf("environment output = %q, want %q", got, want)
	}

	var directory bytes.Buffer
	job.Action = workflow.Command{Path: "/bin/pwd"}
	if _, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: &directory}); err != nil {
		t.Fatal(err)
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(directory.String()); got != workingDirectory {
		t.Fatalf("working directory = %q, want %q", got, workingDirectory)
	}

	relativeBackend, err := New(Options{Workspace: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	directory.Reset()
	job.Action = workflow.Command{Path: "/bin/pwd", Dir: "backend/local"}
	if _, err := relativeBackend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: &directory}); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(directory.String()), workingDirectory; got != want {
		t.Fatalf("relative workspace directory = %q, want %q", got, want)
	}
}

func TestCheckValidatesWithoutExecutionAndExecuteReturnsExitStatus(t *testing.T) {
	backend, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}

	invalid := workflow.Job{ID: "missing", Action: workflow.Command{Path: "no-such-local-backend-command"}}
	diagnostics, err := backend.Check(context.Background(), invalid)
	if err != nil {
		t.Fatal(err)
	}
	if len(diagnostics) == 0 {
		t.Fatal("Check accepted a missing executable")
	}
	if _, err := backend.Execute(context.Background(), engine.JobInvocation{Job: invalid}, engine.JobOutput{}); err == nil {
		t.Fatal("Execute accepted a missing executable")
	}

	invalidEnvironment := workflow.Job{ID: "environment", Action: workflow.Command{
		Path: "/usr/bin/true",
		Env:  map[string]string{"NOT=VALID": "value"},
	}}
	diagnostics, err = backend.Check(context.Background(), invalidEnvironment)
	if err != nil {
		t.Fatal(err)
	}
	if len(diagnostics) == 0 || diagnostics[0].Code != "local.environment.invalid" {
		t.Fatalf("invalid environment diagnostics = %#v", diagnostics)
	}

	job := workflow.Job{ID: "exit", Action: workflow.Command{Path: "/bin/sh", Args: []string{"-c", "exit 7"}}}
	result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{})
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 7 {
		t.Fatalf("exit code = %d, want 7", result.ExitCode)
	}

	file, err := os.CreateTemp(".", ".local-backend-invalid-executable-")
	if err != nil {
		t.Fatal(err)
	}
	fileName := file.Name()
	defer os.Remove(fileName)
	if _, err := file.WriteString("not an executable format"); err != nil {
		t.Fatal(err)
	}
	if err := file.Chmod(0o755); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	executable, err := filepath.Abs(fileName)
	if err != nil {
		t.Fatal(err)
	}
	invalidExecutable := workflow.Job{ID: "launch", Action: workflow.Command{Path: executable}}
	diagnostics, err = backend.Check(context.Background(), invalidExecutable)
	if err != nil || len(diagnostics) != 0 {
		t.Fatalf("Check rejected executable before launch: diagnostics=%#v err=%v", diagnostics, err)
	}
	_, err = backend.Execute(context.Background(), engine.JobInvocation{Job: invalidExecutable}, engine.JobOutput{})
	if !errors.Is(err, syscall.ENOEXEC) {
		t.Fatalf("Execute launch error = %v, want exec format error", err)
	}
}

func TestServiceContainersRequireOCIBackend(t *testing.T) {
	backend, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{
		ID: "job", Action: workflow.Command{Path: "/bin/sh"},
		Services: []workflow.Service{{Image: "postgres"}},
	}
	diagnostics, err := backend.Check(context.Background(), job)
	if err != nil || len(diagnostics) != 1 || diagnostics[0].Code != "local.services.unsupported" {
		t.Fatalf("diagnostics = %#v, error = %v", diagnostics, err)
	}
	if _, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{}); err == nil {
		t.Fatal("local backend executed a job with services")
	}
}

func TestExecuteSurfacesOutputErrors(t *testing.T) {
	backend, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("output failed")
	job := workflow.Job{ID: "output", Action: workflow.Command{Path: "/bin/echo", Args: []string{"hello"}}}
	_, err = backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: errorWriter{err: writeErr}})
	if !errors.Is(err, writeErr) {
		t.Fatalf("Execute error = %v, want wrapped %v", err, writeErr)
	}
}

func TestWriterContextErrorIsNotReportedAsCancellation(t *testing.T) {
	backend, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("sink closed")
	job := workflow.Job{ID: "output", Action: workflow.Command{Path: "/bin/echo", Args: []string{"hello"}}}
	_, err = backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: errorWriter{err: errors.Join(sentinel, context.Canceled)}})
	if err == nil || errors.Is(err, context.Canceled) || !errors.Is(err, sentinel) {
		t.Fatalf("Execute error = %v, want infrastructure error hiding context.Canceled", err)
	}
}

func TestExecuteTimeoutReturns124(t *testing.T) {
	grace := 3 * time.Second
	backend, err := New(Options{GracePeriod: grace})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{ID: "timeout", Action: workflow.Command{
		Path:    "/bin/sleep",
		Args:    []string{"10"},
		Timeout: 75 * time.Millisecond,
	}}
	start := time.Now()
	result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != timeoutExitCode || result.FailureKind != workflow.FailureJobTimeout {
		t.Fatalf("timeout result = %+v, want exit %d and job_execution_timeout", result, timeoutExitCode)
	}
	// sleep honours SIGTERM, so cleanup must not wait for the grace period.
	if limit := job.Action.Timeout + grace/2; elapsed < job.Action.Timeout || elapsed > limit {
		t.Fatalf("timeout cleanup took %s, want between %s and %s", elapsed, job.Action.Timeout, limit)
	}
}

func TestCallerCancellationDuringTimeoutCleanupKeepsTimeoutResult(t *testing.T) {
	backend, err := New(Options{GracePeriod: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The ignored SIGTERM is inherited by sleep, so cleanup waits for the
	// grace period; the caller cancels while it does.
	job := workflow.Job{ID: "timeout-then-cancel", Action: workflow.Command{
		Path:    "/bin/sh",
		Args:    []string{"-c", `trap "" TERM; /bin/sleep 30`},
		Timeout: 100 * time.Millisecond,
	}}
	timer := time.AfterFunc(400*time.Millisecond, cancel)
	defer timer.Stop()
	result, err := backend.Execute(ctx, engine.JobInvocation{Job: job}, engine.JobOutput{})
	if err != nil || result.ExitCode != timeoutExitCode || result.FailureKind != workflow.FailureJobTimeout {
		t.Fatalf("Execute = %+v, %v; want timeout exit %d and classification", result, err, timeoutExitCode)
	}
	if ctx.Err() == nil {
		t.Fatal("caller context was not cancelled during cleanup")
	}
}

func TestCancellationKillsProcessGroupAfterParentExits(t *testing.T) {
	grace := 130 * time.Millisecond
	backend, err := New(Options{GracePeriod: grace})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &cancelOnOutputWriter{cancel: cancel, triggered: make(chan outputSignal, 1)}
	var stderr bytes.Buffer
	job := workflow.Job{ID: "tree", Action: workflow.Command{
		Path: "/bin/sh",
		Args: []string{"-c", `/bin/sh -c 'trap "" TERM; /bin/sleep 0.1; /bin/sleep 30 & child=$!; echo $$ $child; wait' & wait`},
	}}
	result := make(chan error, 1)
	go func() {
		_, runErr := backend.Execute(ctx, engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: writer, Stderr: &stderr})
		result <- runErr
	}()

	var cancelledAt time.Time
	var pidText string
	select {
	case signal := <-writer.triggered:
		pidText = signal.text
		cancelledAt = signal.at
	case <-time.After(5 * time.Second):
		select {
		case runErr := <-result:
			t.Fatalf("background process did not emit its PID; Execute returned %v; stderr=%q", runErr, stderr.String())
		default:
			t.Fatalf("background process did not emit its PID; Execute is still waiting; stderr=%q", stderr.String())
		}
	}
	pids := make([]int, 0, 2)
	for _, field := range strings.Fields(pidText) {
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 0 {
			t.Fatalf("invalid child PID output %q: %v", pidText, err)
		}
		pids = append(pids, pid)
	}
	if len(pids) != 2 {
		t.Fatalf("got child PIDs %q, want shell and grandchild PIDs", pidText)
	}
	select {
	case runErr := <-result:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("Execute error = %v, want context cancellation", runErr)
		}
		elapsed := time.Since(cancelledAt)
		if elapsed < grace-20*time.Millisecond || elapsed > grace+2*time.Second {
			t.Fatalf("process cleanup took %s, expected approximately grace %s", elapsed, grace)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not finish after cancelling process group")
	}
	for _, pid := range pids {
		waitUntil(t, 2*time.Second, func() bool {
			dead, _, err := processDead(pid)
			return err == nil && dead
		}, fmt.Sprintf("process %d to terminate", pid))
	}
}

func TestCancellationWaitsForDescendantsWithClosedPipesAfterLeaderExits(t *testing.T) {
	grace := 100 * time.Millisecond
	backend, err := New(Options{GracePeriod: grace})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &cancelOnOutputWriter{cancel: cancel, triggered: make(chan outputSignal, 1)}
	// The leader dies on SIGTERM and is reaped during the grace period; the
	// descendant ignores SIGTERM and holds no output pipe, so only the
	// post-SIGKILL group wait can observe it.
	job := workflow.Job{ID: "closed-pipes", Action: workflow.Command{
		Path: "/bin/sh",
		Args: []string{"-c", `/bin/sh -c 'trap "" TERM; echo $$; exec /bin/sleep 30 >/dev/null 2>&1' & wait`},
	}}
	result := make(chan error, 1)
	go func() {
		_, runErr := backend.Execute(ctx, engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: writer})
		result <- runErr
	}()
	var signal outputSignal
	select {
	case signal = <-writer.triggered:
	case <-time.After(5 * time.Second):
		t.Fatal("descendant did not emit its PID")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(signal.text))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid descendant PID %q: %v", signal.text, err)
	}
	select {
	case runErr := <-result:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("Execute error = %v, want context cancellation", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not finish")
	}
	// No polling: the descendant must already be dead (gone or an orphaned
	// zombie awaiting its new parent) when Execute returns.
	assertProcessDead(t, strconv.Itoa(pid))
}

func TestNormalExitTerminatesBackgroundPipeHolderWithoutDeadline(t *testing.T) {
	backend, err := New(Options{GracePeriod: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	job := workflow.Job{ID: "pipe-holder", Action: workflow.Command{
		Path: "/bin/sh",
		Args: []string{"-c", `/bin/sleep 1000 & echo $!; exit 0`},
	}}
	result, err := executeWithin(t, 5*time.Second, backend, job, engine.JobOutput{Stdout: &stdout})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("Execute = %#v, %v; want exit 0 without error", result, err)
	}
	assertProcessDead(t, stdout.String())
}

func TestNormalExitTerminatesBackgroundProcessWithClosedPipes(t *testing.T) {
	backend, err := New(Options{GracePeriod: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	job := workflow.Job{ID: "closed-pipes-normal", Action: workflow.Command{
		Path: "/bin/sh",
		Args: []string{"-c", `/bin/sleep 1000 >/dev/null 2>&1 & echo $!; exit 3`},
	}}
	result, err := executeWithin(t, 5*time.Second, backend, job, engine.JobOutput{Stdout: &stdout})
	if err != nil || result.ExitCode != 3 {
		t.Fatalf("Execute = %#v, %v; want exit 3 without error", result, err)
	}
	assertProcessDead(t, stdout.String())
}

func TestOutputFailureTerminatesBackgroundProcess(t *testing.T) {
	backend, err := New(Options{GracePeriod: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("output failed")
	for name, script := range map[string]string{
		"leader exits":   `/bin/sleep 1000 >/dev/null 2>&1 & echo $! >&2; echo out; exit 0`,
		"leader running": `/bin/sleep 1000 >/dev/null 2>&1 & echo $! >&2; echo out; wait`,
	} {
		t.Run(name, func(t *testing.T) {
			var stderr lockedBuffer
			job := workflow.Job{ID: "output-failure", Action: workflow.Command{Path: "/bin/sh", Args: []string{"-c", script}}}
			_, err := executeWithin(t, 5*time.Second, backend, job, engine.JobOutput{Stdout: errorWriter{err: writeErr}, Stderr: &stderr})
			if !errors.Is(err, writeErr) {
				t.Fatalf("Execute error = %v, want wrapped %v", err, writeErr)
			}
			assertProcessDead(t, stderr.String())
		})
	}
}

func TestEscapedPipeHolderIsBoundedAndReported(t *testing.T) {
	setsid, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid is unavailable")
	}
	backend, err := New(Options{GracePeriod: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	var stderr lockedBuffer
	job := workflow.Job{ID: "escaped", Action: workflow.Command{
		Path: "/bin/sh",
		Args: []string{"-c", setsid + ` /bin/sh -c 'echo $$ >&2; exec /bin/sleep 1000' & /bin/sleep 0.2; exit 0`},
	}}
	_, err = executeWithin(t, 5*time.Second, backend, job, engine.JobOutput{Stderr: &stderr})
	if pid, convErr := strconv.Atoi(strings.TrimSpace(stderr.String())); convErr == nil {
		defer syscall.Kill(pid, syscall.SIGKILL)
	}
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("Execute error = %v, want exec.ErrWaitDelay", err)
	}
}

func TestCancelledCleanupFailureIsInfrastructureError(t *testing.T) {
	injected := errors.New("injected signal failure")
	original := signalGroup
	signalGroup = func(pgid int, signal syscall.Signal) error {
		err := original(pgid, signal)
		if signal == syscall.SIGTERM {
			return errors.Join(injected, err)
		}
		return err
	}
	defer func() { signalGroup = original }()

	backend, err := New(Options{GracePeriod: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{ID: "cleanup-failure", Action: workflow.Command{
		Path: "/bin/sh",
		Args: []string{"-c", `echo started; exec /bin/sleep 30`},
	}}

	t.Run("backend", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		writer := &cancelOnOutputWriter{cancel: cancel, triggered: make(chan outputSignal, 1)}
		_, err := backend.Execute(ctx, engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: writer})
		if !errors.Is(err, injected) || errors.Is(err, context.Canceled) {
			t.Fatalf("Execute error = %v; want injected cleanup failure not classified as cancellation", err)
		}
	})

	t.Run("engine", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		runner, err := engine.New(engine.Options{
			Backends: map[string]engine.Backend{"local": backend},
			Output: func(context.Context, engine.JobIdentity) (engine.JobOutput, error) {
				return engine.JobOutput{Stdout: &cancelOnOutputWriter{cancel: cancel, triggered: make(chan outputSignal, 1)}}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		graph, err := workflow.New([]workflow.Job{job})
		if err != nil {
			t.Fatal(err)
		}
		planned, err := runner.Plan(context.Background(), engine.PlanRequest{Workflow: graph, Backend: "local"})
		if err != nil || planned.Plan == nil {
			t.Fatalf("Plan = %#v, %v", planned.Diagnostics, err)
		}
		_, err = runner.Run(ctx, planned.Plan, engine.RunOptions{})
		if !errors.Is(err, injected) {
			t.Fatalf("Run error = %v; want surfaced cleanup failure", err)
		}
	})
}

// The output drain bound starts only after owned cleanup has finished, so a
// grace period longer than the one-second minimum bound must not turn a clean
// cancellation of a TERM-ignoring pipe holder into an infrastructure error.
func TestLongGraceCancellationOfPipeHolderIsCleanCancellation(t *testing.T) {
	grace := 1200 * time.Millisecond
	backend, err := New(Options{GracePeriod: grace})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &cancelOnOutputWriter{cancel: cancel, triggered: make(chan outputSignal, 1)}
	job := workflow.Job{ID: "long-grace", Action: workflow.Command{
		Path: "/bin/sh",
		Args: []string{"-c", `/bin/sh -c 'trap "" TERM; echo $$; exec /bin/sleep 30' & wait`},
	}}
	start := time.Now()
	_, err = backend.Execute(ctx, engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: writer})
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) || errors.Is(err, exec.ErrWaitDelay) || strings.Contains(err.Error(), "interrupted by") {
		t.Fatalf("Execute error = %v; want clean context cancellation", err)
	}
	if elapsed < grace || elapsed > grace+2*time.Second {
		t.Fatalf("Execute took %s; want full grace %s before SIGKILL", elapsed, grace)
	}
	signal := <-writer.triggered
	assertProcessDead(t, signal.text)
}

func TestConcurrentExecuteCalls(t *testing.T) {
	backend, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	const executions = 8
	var wait sync.WaitGroup
	errs := make(chan error, executions)
	for range executions {
		wait.Add(1)
		go func() {
			defer wait.Done()
			var stdout bytes.Buffer
			job := workflow.Job{ID: "parallel", Action: workflow.Command{Path: "/bin/echo", Args: []string{"ok"}}}
			result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: &stdout})
			if err == nil && (result.ExitCode != 0 || strings.TrimSpace(stdout.String()) != "ok") {
				err = fmt.Errorf("unexpected execution result: exit=%d output=%q", result.ExitCode, stdout.String())
			}
			errs <- err
		}()
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

// assertProcessDead checks without polling that the process is gone or is an
// orphaned zombie awaiting its new parent.
func assertProcessDead(t *testing.T, pidText string) {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(pidText))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid PID %q: %v", pidText, err)
	}
	dead, detail, err := processDead(pid)
	if err != nil {
		t.Fatal(err)
	}
	if !dead {
		syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("process %d still running after Execute returned: %s", pid, detail)
	}
}

func TestExecuteRunsInAttemptWorkspaceAndBindsPlaceholder(t *testing.T) {
	source, attempt := t.TempDir(), t.TempDir()
	backend, err := New(Options{Workspace: source})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	job := workflow.Job{ID: "pwd", Action: workflow.Command{
		Path: "/bin/sh", Args: []string{"-c", `pwd; echo "$ROOT"; echo "$PARENT"`},
		Env: map[string]string{"ROOT": workflow.WorkspacePlaceholder, "PARENT": workflow.WorkspaceParentPlaceholder},
	}}
	invocation := engine.JobInvocation{Job: job, Workspace: attempt}
	if _, err := backend.Execute(context.Background(), invocation, engine.JobOutput{Stdout: &stdout}); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(attempt)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(stdout.String())
	if len(lines) != 3 || (lines[0] != attempt && lines[0] != resolved) || lines[1] != attempt || lines[2] != filepath.Dir(attempt) {
		t.Fatalf("output = %q, want attempt workspace %s", stdout.String(), attempt)
	}

	invocation.Job.Action.Dir = ".."
	if _, err := backend.Execute(context.Background(), invocation, engine.JobOutput{Stdout: &stdout}); err == nil {
		t.Fatal("command directory outside the attempt workspace was accepted")
	}
}
