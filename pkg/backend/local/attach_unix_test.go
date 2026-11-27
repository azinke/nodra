//go:build linux

package local

import (
	"bytes"
	"context"
	"errors"
	"io"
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
	"github.com/azinke/nodra/pkg/liveattach"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

func attachDirectory(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp(".", "attach-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestAttachedShellUsesAttemptEnvironmentTerminalAndLifetime(t *testing.T) {
	root := attachDirectory(t)
	server, err := liveattach.NewServer(filepath.Join(root, "ipc"))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	backend, err := New(Options{Workspace: root, Attach: server, Environment: map[string]string{"PATH": os.Getenv("PATH"), "BASE": "base"}})
	if err != nil {
		t.Fatal(err)
	}
	value, _ := secret.NewValue([]byte("granted-token"))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	identity := engine.JobIdentity{RunID: "child-run", JobID: "child/job", Attempt: 2}
	var logs bytes.Buffer
	jobDone := make(chan error, 1)
	go func() {
		result, err := backend.Execute(ctx, engine.JobInvocation{
			Identity: identity, Workspace: root, Secrets: map[string]secret.Value{"TOKEN": value},
			Job: workflow.Job{ID: identity.JobID, Action: workflow.Command{
				Path: "/bin/sh", Args: []string{"-c", "while [ ! -f release ]; do sleep 0.01; done"},
				Env: map[string]string{"BASE": "job"},
			}},
		}, engine.JobOutput{Stdout: &logs, Stderr: &logs})
		if result.ExitCode != 0 && err == nil {
			err = errors.New("job failed")
		}
		jobDone <- err
	}()
	for {
		attempts, err := liveattach.List(ctx, filepath.Join(root, "ipc"))
		if err != nil {
			t.Fatal(err)
		}
		if len(attempts) == 1 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("attempt not published")
		}
		time.Sleep(5 * time.Millisecond)
	}
	var output bytes.Buffer
	script := "printf 'CHECK:%s:%s\\n' \"$BASE\" \"$TOKEN\"; pwd; stty size </dev/tty; [ -t 0 ] || echo PIPED-INPUT; sleep 100 & echo $! > shell.pid; touch release; sleep 100\n"
	err = liveattach.AttachIdentity(ctx, filepath.Join(root, "ipc"), identity, "", strings.NewReader(script), &output, nil)
	if err != nil {
		t.Fatalf("normal job completion attach: %v; output %q", err, output.String())
	}
	if err := <-jobDone; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "CHECK:job:granted-token") || !strings.Contains(output.String(), root) ||
		!strings.Contains(output.String(), "24 80") || !strings.Contains(output.String(), "PIPED-INPUT") || !strings.Contains(output.String(), "Job attempt finished") {
		t.Fatalf("shell output %q", output.String())
	}
	if logs.Len() != 0 {
		t.Fatalf("attachment leaked into job logs: %q", logs.String())
	}
	data, err := os.ReadFile(filepath.Join(root, "shell.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	if err := syscall.Kill(pid, 0); err == nil {
		// Unreapable orphan zombies are dead, not leaked shell processes.
		if running, scanErr := processRunning(pid); scanErr != nil || running {
			t.Fatalf("shell child %d still running: %v", pid, scanErr)
		}
	}
}

func TestUnavailableAttachmentDoesNotChangeNormalJobExecution(t *testing.T) {
	root := attachDirectory(t)
	server, err := liveattach.NewServer(filepath.Join(root, "ipc"))
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	backend, err := New(Options{Workspace: root, Attach: server})
	if err != nil {
		t.Fatal(err)
	}
	result, err := backend.Execute(context.Background(), engine.JobInvocation{
		Identity: engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1},
		Job:      workflow.Job{ID: "job", Action: workflow.Command{Path: "/bin/sh", Args: []string{"-c", "exit 7"}}},
	}, engine.JobOutput{})
	if err != nil || result.ExitCode != 7 {
		t.Fatalf("execution = %#v %v", result, err)
	}
	select {
	case <-server.Errors():
	default:
		t.Fatal("optional registration failure was not reported")
	}
}

func TestRetainedShellAfterCommandFailure(t *testing.T) {
	for _, cancelRun := range []bool{false, true} {
		name := "failure window expires"
		if cancelRun {
			name = "run canceled"
		}
		t.Run(name, func(t *testing.T) {
			root := attachDirectory(t)
			ipc := filepath.Join(root, "ipc")
			server, err := liveattach.NewServer(ipc)
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			wait := 200 * time.Millisecond
			if cancelRun {
				wait = time.Minute
			}
			failurePause := make(chan struct{}, 1)
			backend, err := New(Options{
				Workspace: root, Attach: server, KeepAttachedShell: true, FailureShellWait: wait,
				OnFailureShell: func(context.Context, engine.JobIdentity) { failurePause <- struct{}{} },
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			jobCtx, stopJob := context.WithCancel(ctx)
			defer stopJob()
			identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
			type outcome struct {
				result engine.JobResult
				err    error
			}
			jobDone := make(chan outcome, 1)
			go func() {
				result, err := backend.Execute(jobCtx, engine.JobInvocation{
					Identity: identity, Workspace: root,
					Job: workflow.Job{ID: identity.JobID, Action: workflow.Command{
						Path: "/bin/sh", Args: []string{"-c", "while [ ! -f release ]; do /bin/sleep 0.01; done; exit 7"},
					}},
				}, engine.JobOutput{})
				jobDone <- outcome{result, err}
			}()
			waitForAttempt := func(wantVisible bool) {
				t.Helper()
				for ctx.Err() == nil {
					attempts, err := liveattach.List(ctx, ipc)
					if err != nil {
						t.Fatal(err)
					}
					if (len(attempts) != 0) == wantVisible {
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
				t.Fatalf("attempt visibility never became %t", wantVisible)
			}
			waitForAttempt(true)
			var output bytes.Buffer
			started := time.Now()
			shellDone := make(chan error, 1)
			go func() {
				script := strings.NewReader("/bin/touch release; /bin/sleep 100\n")
				shellDone <- liveattach.AttachIdentity(ctx, ipc, identity, "", script, &output, nil)
			}()
			waitForAttempt(false)
			if cancelRun {
				stopJob()
			}
			select {
			case err := <-shellDone:
				if err != nil || !strings.Contains(output.String(), "Job attempt finished") {
					t.Fatalf("shell shutdown: %v, output %q", err, output.String())
				}
			case <-ctx.Done():
				t.Fatal("retained shell did not close")
			}
			select {
			case result := <-jobDone:
				if cancelRun {
					if !errors.Is(result.err, context.Canceled) {
						t.Fatalf("canceled run returned %+v", result)
					}
				} else if result.err != nil || result.result.ExitCode != 7 || time.Since(started) < wait {
					t.Fatalf("failure window returned %+v after %s", result, time.Since(started))
				}
			case <-ctx.Done():
				t.Fatal("job did not finish after the retained shell closed")
			}
			select {
			case <-failurePause:
				t.Fatal("opened a second failure pause after retaining the shell")
			default:
			}
		})
	}
}

func TestFailureShellReturnsCleanupError(t *testing.T) {
	root := attachDirectory(t)
	server, err := liveattach.NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- waitForFailureShell(ctx, server, identity,
			func(context.Context, string, io.Reader, io.Writer, io.Writer) error {
				return liveattach.ErrShellCleanup
			},
			time.Minute, io.Discard, func(context.Context, engine.JobIdentity) { close(ready) })
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("failure shell not registered")
	}
	if err := liveattach.AttachIdentity(ctx, root, identity, "", nil, nil, nil); err == nil {
		t.Fatal("attachment did not report the cleanup failure")
	}
	select {
	case err := <-done:
		if !errors.Is(err, liveattach.ErrShellCleanup) {
			t.Fatalf("failure shell retirement error = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("failure shell did not finish after the cleanup failure")
	}
}

func TestCanceledForegroundStopsBeforeShellFinishesCleanup(t *testing.T) {
	root := attachDirectory(t)
	server, err := liveattach.NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	jobCtx, stopJob := context.WithCancel(ctx)
	defer stopJob()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	ready, shellStarted, finishShell := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(finishShell) }) }
	defer release()
	jobDone := make(chan error, 1)
	go func() {
		_, interrupted, _, err := runProcessAttached(jobCtx, "/bin/sh", []string{"-c", "echo $$ > pid; exec /bin/sleep 30"}, root,
			nil, engine.JobOutput{Stdout: io.Discard, Stderr: io.Discard}, 50*time.Millisecond, func() *liveattach.Registration {
				attachment, err := server.RegisterRetainable(jobCtx, identity, "local", func(ctx context.Context, _ string, _ io.Reader, _, _ io.Writer) error {
					close(shellStarted)
					<-ctx.Done()
					<-finishShell
					return nil
				})
				if err == nil {
					close(ready)
				}
				return attachment
			}, true, 0)
		if !interrupted {
			err = errors.Join(err, errors.New("foreground was not canceled"))
		}
		jobDone <- err
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("attempt not published")
	}
	shellDone := make(chan error, 1)
	go func() { shellDone <- liveattach.AttachIdentity(ctx, root, identity, "", nil, nil, nil) }()
	select {
	case <-shellStarted:
	case err := <-shellDone:
		t.Fatalf("shell closed before it started: %v", err)
	case <-ctx.Done():
		t.Fatal("shell not started")
	}
	var pid int
	waitUntil(t, time.Second, func() bool {
		data, err := os.ReadFile(filepath.Join(root, "pid"))
		if err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		return pid > 0
	}, "foreground PID")
	stopJob()
	waitUntil(t, time.Second, func() bool {
		running, err := processRunning(pid)
		return err == nil && !running
	}, "foreground process to stop independently of shell cleanup")
	select {
	case err := <-jobDone:
		t.Fatalf("attempt completed while shell cleanup was still pending: %v", err)
	default:
	}
	release()
	select {
	case err := <-jobDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("job did not finish after the shell cleaned up")
	}
}

func runPipedShell(t *testing.T, ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	t.Helper()
	var output bytes.Buffer
	err := runAttachedCommand(ctx, "/bin/sh", args, attachDirectory(t), []string{"PATH=" + os.Getenv("PATH")}, stdin, &output, &output, true)
	return output.String(), err
}

func TestPipedShellInputIsExactAndEnds(t *testing.T) {
	for name, test := range map[string]struct {
		args        []string
		input, want string
	}{
		// A terminal cannot end an unterminated line held by a line editor.
		// The terminal stays controlling: /dev/tty has the attachment size.
		"newline-free command": {
			input: "[ -t 0 ] || stty size </dev/tty; echo A$((1+1))",
			want:  "24 80\r\nA2",
		},
		// Keep the script separate so shells that read ahead do not consume
		// the bytes meant for the command.
		"command reads stdin": {
			args:  []string{"-c", "exec od -An -tx1"},
			input: "ab\x01c",
			want:  " 61 62 01 63\r\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			output, err := runPipedShell(t, ctx, strings.NewReader(test.input), test.args...)
			if err != nil || ctx.Err() != nil || !strings.Contains(output, test.want) {
				t.Fatalf("err=%v ctx=%v output %q", err, ctx.Err(), output)
			}
		})
	}
}

func TestPipedZshReadsCommandsFromInput(t *testing.T) {
	shell, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var output bytes.Buffer
	err = runAttachedCommand(ctx, shell, nil, attachDirectory(t), []string{"PATH=" + os.Getenv("PATH")},
		strings.NewReader("echo ZSH-EOF"), &output, &output, true)
	if err != nil || ctx.Err() != nil || !strings.Contains(output.String(), "ZSH-EOF") {
		t.Fatalf("err=%v ctx=%v output %q", err, ctx.Err(), output.String())
	}
}

func TestPipedShellExitDoesNotWaitForOpenInput(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	go writer.Write([]byte("exit 3\n"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := runPipedShell(t, ctx, reader)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 || ctx.Err() != nil {
		t.Fatalf("err=%v ctx=%v output %q", err, ctx.Err(), output)
	}
}

func TestPipedShellFailureIsReported(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// A failing newline-free last command sets the shell's EOF status.
	_, err := runPipedShell(t, ctx, strings.NewReader("true; false"))
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("failed piped script: %v", err)
	}
	// Closing the terminal output does not end a running script early.
	_, err = runPipedShell(t, ctx, strings.NewReader("exec >/dev/null 2>&1; sleep 1.2; exit 7"))
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("script without terminal output: %v", err)
	}
	// A script's own SIGKILL is a failure, unlike cleanup's SIGKILL.
	_, err = runPipedShell(t, ctx, strings.NewReader("kill -KILL $$"))
	if !errors.As(err, &exitErr) || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("self-killed piped script: %v", err)
	}
	// Stands in for a shell that fails before reading its input.
	err = runAttachedCommand(ctx, "/bin/false", nil, attachDirectory(t), nil, strings.NewReader("echo unused\n"), io.Discard, io.Discard, true)
	if !errors.As(err, &exitErr) {
		t.Fatalf("failed shell: %v", err)
	}
}

func TestTerminalShellExitStatusIsNotReported(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := RunAttachedCommand(ctx, "/bin/sh", []string{"-i"}, attachDirectory(t), []string{"PATH=" + os.Getenv("PATH")}, strings.NewReader("exit 3\n"), io.Discard, io.Discard); err != nil || ctx.Err() != nil {
		t.Fatalf("err=%v ctx=%v", err, ctx.Err())
	}
}

func TestPipedShellCancellationEndsSessionWithOpenInput(t *testing.T) {
	root := attachDirectory(t)
	reader, writer := io.Pipe()
	defer writer.Close()
	pidFile := filepath.Join(root, "child.pid")
	go writer.Write([]byte("sleep 100 & echo $$ $! > " + pidFile + "\n"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := runPipedShell(t, ctx, reader)
		done <- err
	}()
	var sid, pid int
	for deadline := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(5 * time.Millisecond) {
		data, _ := os.ReadFile(pidFile)
		if fields := strings.Fields(string(data)); len(fields) == 2 {
			sid, _ = strconv.Atoi(fields[0])
			pid, _ = strconv.Atoi(fields[1])
		}
		if time.Now().After(deadline) {
			t.Fatal("shell did not start its child")
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled shell did not return while its input stayed open")
	}
	// Without job control the child shares the shell's process group, so
	// check the whole session.
	if members, err := sessionMembers(sid); err != nil || len(members) != 0 {
		t.Fatalf("shell session %d (child %d) still running: %v %v", sid, pid, members, err)
	}
}

func TestTerminalShellInputStaysOnTerminal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var output bytes.Buffer
	err := RunAttachedCommand(ctx, "/bin/sh", []string{"-i"}, attachDirectory(t), []string{"PATH=" + os.Getenv("PATH"), "PS1=$ "}, strings.NewReader("[ -t 0 ] && echo TERMINAL-$((1+1)); exit\n"), &output, &output)
	if err != nil || ctx.Err() != nil || !strings.Contains(output.String(), "TERMINAL-2") {
		t.Fatalf("err=%v ctx=%v output %q", err, ctx.Err(), output.String())
	}
}

// processRunning reports whether pid exists and is not a zombie.
func processRunning(pid int) (bool, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	fields := strings.Fields(string(data[bytes.LastIndexByte(data, ')')+1:]))
	return len(fields) > 0 && fields[0] != "Z" && fields[0] != "X", nil
}

type slowWriter struct {
	mu     sync.Mutex
	output bytes.Buffer
}

func (writer *slowWriter) Write(data []byte) (int, error) {
	time.Sleep(2 * time.Millisecond)
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.output.Write(data)
}

func (writer *slowWriter) String() string {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.output.String()
}

func TestAttachedShellOutputIsDrainedAfterExit(t *testing.T) {
	// The shell exits while most output is still buffered in the terminal.
	script := "head -c 50000 /dev/zero | tr '\\0' x; echo END"
	for name, run := range map[string]func(context.Context, io.Writer) error{
		"pipe": func(ctx context.Context, output io.Writer) error {
			return runAttachedCommand(ctx, "/bin/sh", nil, attachDirectory(t), []string{"PATH=" + os.Getenv("PATH")}, strings.NewReader(script), output, output, true)
		},
		"terminal": func(ctx context.Context, output io.Writer) error {
			return RunAttachedCommand(ctx, "/bin/sh", []string{"-i"}, attachDirectory(t), []string{"PATH=" + os.Getenv("PATH"), "PS1="}, strings.NewReader("stty -echo; "+script+"; exit\n"), output, output)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			output := &slowWriter{}
			err := run(ctx, output)
			if err != nil || ctx.Err() != nil || strings.Count(output.String(), "x") < 50000 || !strings.Contains(output.String(), "END") {
				t.Fatalf("err=%v ctx=%v received %d bytes", err, ctx.Err(), len(output.String()))
			}
		})
	}
}

type failingWriter struct{ err error }

func (writer failingWriter) Write([]byte) (int, error) { return 0, writer.err }

func TestAttachedShellOutputWriterErrorIsReported(t *testing.T) {
	for _, writerErr := range []error{os.ErrClosed, syscall.EIO} {
		reader, writer := io.Pipe()
		go writer.Write([]byte("echo output; sleep 100\n"))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := runAttachedCommand(ctx, "/bin/sh", nil, attachDirectory(t), []string{"PATH=" + os.Getenv("PATH")}, reader, failingWriter{writerErr}, failingWriter{writerErr}, true)
		if !errors.Is(err, writerErr) || ctx.Err() != nil {
			t.Fatalf("writer error %v: err=%v ctx=%v", writerErr, err, ctx.Err())
		}
		cancel()
		writer.Close()
	}
}

func TestAttachedShellOutputDrainIsBounded(t *testing.T) {
	previous := outputDrainTimeout
	outputDrainTimeout = 200 * time.Millisecond
	defer func() { outputDrainTimeout = previous }()
	root := attachDirectory(t)
	pidFile := filepath.Join(root, "escaped.pid")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// A process outside the session keeps the terminal open past cleanup.
	output := &slowWriter{}
	err := runAttachedCommand(ctx, "/bin/sh", nil, root, []string{"PATH=" + os.Getenv("PATH")},
		strings.NewReader("setsid sh -c 'echo $$ > "+pidFile+"; sleep 0.5; echo LATE; exec sleep 100' & while [ ! -s "+pidFile+" ]; do sleep 0.01; done"), output, output, true)
	// Closing the master must stop the copier: no output after return.
	time.Sleep(time.Second)
	if strings.Contains(output.String(), "LATE") {
		t.Fatal("terminal output was copied after the attachment returned")
	}
	if data, readErr := os.ReadFile(pidFile); readErr == nil {
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(data))); pid > 0 {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	if err == nil || !strings.Contains(err.Error(), "output did not stop") || ctx.Err() != nil {
		t.Fatalf("err=%v ctx=%v", err, ctx.Err())
	}
}
