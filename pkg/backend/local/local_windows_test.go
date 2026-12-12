//go:build windows

package local

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
	"golang.org/x/sys/windows"
)

func TestWindowsLocalHelper(t *testing.T) {
	pos := -1
	for i, arg := range os.Args {
		if arg == "--local-windows-helper" {
			pos = i + 1
			break
		}
	}
	if pos < 0 {
		return
	}
	args := os.Args[pos:]
	switch args[0] {
	case "inspect":
		dir, _ := os.Getwd()
		_ = json.NewEncoder(os.Stdout).Encode(struct {
			Dir  string
			Env  []string
			Args []string
		}{dir, os.Environ(), args[1:]})
		_, _ = fmt.Fprint(os.Stderr, "stderr-data")
	case "exit":
		os.Exit(7)
	case "sleep":
		_, _ = fmt.Fprintln(os.Stdout, "ready")
		time.Sleep(30 * time.Second)
	case "attach-read":
		var mode uint32
		cwd, cwdErr := os.Stat(".")
		want, wantErr := os.Stat(args[1])
		if cwdErr != nil || wantErr != nil || !os.SameFile(cwd, want) ||
			windows.GetConsoleMode(windows.Handle(os.Stdin.Fd()), &mode) != nil ||
			windows.GetConsoleMode(windows.Handle(os.Stdout.Fd()), &mode) != nil {
			os.Exit(5)
		}
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil {
			os.Exit(6)
		}
		_, _ = fmt.Fprintf(os.Stdout, "PTY:%s:%s\n", os.Getenv("NODRA_PTY"), strings.TrimSpace(line))
	case "tree":
		exe, _ := os.Executable()
		childArgs := []string{exe, "-test.run=^TestWindowsLocalHelper$", "--", "--local-windows-helper", "mark", args[1]}
		if len(args) > 3 && args[2] == "wait" {
			childArgs = append(childArgs, args[3])
		}
		child, err := os.StartProcess(exe, childArgs, &os.ProcAttr{
			Env: os.Environ(), Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
			Sys: &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP},
		})
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		pid := child.Pid
		_, _ = fmt.Fprintln(os.Stdout, os.Getpid(), pid)
		_ = child.Release()
		if len(args) > 4 {
			if err := os.WriteFile(args[4], fmt.Appendf(nil, "%d\n", pid), 0600); err != nil {
				os.Exit(7)
			}
			time.Sleep(30 * time.Second)
		} else if len(args) > 2 && args[2] == "wait" {
			time.Sleep(300 * time.Millisecond)
		}
	case "mark":
		if len(args) > 2 {
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(args[2]); err == nil {
					break
				}
				if time.Now().After(deadline) {
					os.Exit(4)
				}
				time.Sleep(10 * time.Millisecond)
			}
		} else {
			time.Sleep(2 * time.Second)
		}
		_ = os.WriteFile(args[1], []byte("survived"), 0600)
	default:
		os.Exit(3)
	}
	os.Exit(0)
}

func windowsHelperCommand(t *testing.T, mode string, args ...string) workflow.Command {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return workflow.Command{Path: exe, Args: append([]string{"-test.run=^TestWindowsLocalHelper$", "--", "--local-windows-helper", mode}, args...)}
}

func TestWindowsConPTYConnectsTerminalAndTransfersInput(t *testing.T) {
	if os.Getenv("NODRA_CONPTY_REDIRECTED_PARENT") != "1" {
		t.Run("redirected parent", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsConPTYConnectsTerminalAndTransfersInput$")
			cmd.Env = append(os.Environ(), "NODRA_CONPTY_REDIRECTED_PARENT=1")
			cmd.Stdin = strings.NewReader("")
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("redirected parent: %v (context %v)\n%s", err, ctx.Err(), output)
			}
		})
	}
	workspace := t.TempDir()
	probe := windowsHelperCommand(t, "attach-read", workspace)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var output bytes.Buffer
	err := RunAttachedCommand(ctx, probe.Path, probe.Args, workspace, []string{"NODRA_PTY=approved"}, strings.NewReader("line\r"), &output, nil)
	if err != nil || ctx.Err() != nil || !strings.Contains(output.String(), "PTY:approved:line") {
		t.Fatalf("ConPTY returned %v (context %v), output %q", err, ctx.Err(), output.String())
	}
}

func TestWindowsConPTYPipeCloseCancelsPendingRead(t *testing.T) {
	host, guest, err := consolePipe(windows.PIPE_ACCESS_INBOUND, windows.GENERIC_WRITE, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = windows.CloseHandle(guest)
		_ = host.Close()
	}()
	readDone := make(chan error, 1)
	go func() {
		_, err := host.Read(make([]byte, 1))
		readDone <- err
	}()
	select {
	case err := <-readDone:
		t.Fatalf("read returned before either endpoint closed: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- host.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("closing the overlapped host end waited for the open guest end")
	}
	select {
	case err := <-readDone:
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("canceled read returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read remained blocked after Close")
	}
}

func TestWindowsConPTYCancellationStopsShellTree(t *testing.T) {
	workspace := t.TempDir()
	pidPath := filepath.Join(workspace, "child.pid")
	probe := windowsHelperCommand(t, "tree", filepath.Join(workspace, "child-survived"), "wait", filepath.Join(workspace, "release"), pidPath)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunAttachedCommand(ctx, probe.Path, probe.Args, workspace, nil, nil, io.Discard, nil)
	}()
	var child windows.Handle
	for child == 0 {
		data, err := os.ReadFile(pidPath)
		if err == nil {
			pid, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32)
			if err == nil && pid > 0 {
				child, err = windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
				if err != nil {
					t.Fatal(err)
				}
				break
			}
		}
		select {
		case err := <-done:
			t.Fatalf("ConPTY closed before its descendant was pinned: %v", err)
		case <-ctx.Done():
			t.Fatal("ConPTY child was not started")
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer windows.CloseHandle(child)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ConPTY cleanup: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ConPTY did not shut down on cancellation")
	}
	if status, err := windows.WaitForSingleObject(child, 0); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("shell descendant remained alive: wait status %d, error %v", status, err)
	}
}

func windowsTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(".", ".windows-local-test-")
	if err != nil {
		t.Fatal(err)
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestWindowsExecuteEnvironmentArgumentsAndDirectory(t *testing.T) {
	t.Setenv("NODRA_WINDOWS_NOT_INHERITED", "secret")
	dir := windowsTestDir(t)
	backend, err := New(Options{Workspace: dir, Environment: map[string]string{"Mixed": "base", "BASE": "only"}})
	if err != nil {
		t.Fatal(err)
	}
	command := windowsHelperCommand(t, "inspect", "", `space value`, `quote"slash\`, "λ")
	command.Env = map[string]string{"mIXED": "job", "OTHER": "yes"}
	var stdout, stderr bytes.Buffer
	result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: workflow.Job{Action: command}}, engine.JobOutput{Stdout: &stdout, Stderr: &stderr})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("execute: result=%+v err=%v stderr=%s", result, err, stderr.String())
	}
	var got struct {
		Dir  string
		Env  []string
		Args []string
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &got); err != nil {
		t.Fatalf("decode output %q: %v", stdout.String(), err)
	}
	if !strings.EqualFold(got.Dir, dir) || strings.Join(got.Args, "|") != `|space value|quote"slash\|λ` {
		t.Fatalf("directory/arguments: %+v", got)
	}
	if strings.Join(got.Env, "|") != "BASE=only|mIXED=job|OTHER=yes" {
		t.Fatalf("environment = %q", got.Env)
	}
	if stderr.String() != "stderr-data" {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestWindowsCheckPathAndEnvironment(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := windowsTestDir(t)
	helperExe := filepath.Join(dir, "helper.exe")
	executable, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(helperExe, executable, 0700); err != nil {
		t.Fatal(err)
	}
	backend, err := New(Options{Environment: map[string]string{"Path": dir}})
	if err != nil {
		t.Fatal(err)
	}
	command := windowsHelperCommand(t, "exit")
	command.Path = "helper"
	result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: workflow.Job{Action: command}}, engine.JobOutput{})
	if err != nil || result.ExitCode != 7 {
		t.Fatalf("PATH execution: result=%+v err=%v", result, err)
	}
	for _, path := range []string{"script.cmd", "script.bat", `C:relative.exe`} {
		command.Path = path
		diagnostics, err := backend.Check(context.Background(), workflow.Job{Action: command})
		if err != nil || len(diagnostics) == 0 {
			t.Errorf("Check(%q) = %v, %v", path, diagnostics, err)
		}
	}
	empty, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	command.Path = "helper"
	if diagnostics, err := empty.Check(context.Background(), workflow.Job{Action: command}); err != nil || len(diagnostics) == 0 {
		t.Fatalf("missing explicit PATH accepted: %v, %v", diagnostics, err)
	}
	if _, err := New(Options{Environment: map[string]string{"Path": "a", "PATH": "b"}}); err == nil {
		t.Fatal("duplicate case-insensitive base variables accepted")
	}
	command.Path = exe
	command.Env = map[string]string{"A": "1", "a": "2"}
	if diagnostics, err := backend.Check(context.Background(), workflow.Job{Action: command}); err != nil || len(diagnostics) == 0 {
		t.Fatalf("duplicate job variables accepted: %v, %v", diagnostics, err)
	}
}

func TestWindowsTimeoutCancelAndOutputFailure(t *testing.T) {
	backend, err := New(Options{GracePeriod: 30 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	command := windowsHelperCommand(t, "sleep")
	command.Timeout = 150 * time.Millisecond
	start := time.Now()
	result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: workflow.Job{Action: command}}, engine.JobOutput{})
	if err != nil || result.ExitCode != timeoutExitCode || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout: result=%+v err=%v elapsed=%s", result, err, time.Since(start))
	}
	command.Timeout = 0
	ctx, cancel := context.WithCancel(context.Background())
	writer := windowsCancelWriter{cancel: cancel}
	_, err = backend.Execute(ctx, engine.JobInvocation{Job: workflow.Job{Action: command}}, engine.JobOutput{Stdout: writer})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v", err)
	}
	failure := errors.New("writer failure")
	ctx, cancel = context.WithCancel(context.Background())
	writer = windowsCancelWriter{cancel: cancel, err: failure}
	_, err = backend.Execute(ctx, engine.JobInvocation{Job: workflow.Job{Action: command}}, engine.JobOutput{Stdout: writer})
	if !errors.Is(err, failure) || errors.Is(err, context.Canceled) {
		t.Fatalf("writer failure masked by cancellation: %v", err)
	}
	_, err = backend.Execute(context.Background(), engine.JobInvocation{Job: workflow.Job{Action: command}}, engine.JobOutput{Stdout: windowsContextErrorWriter{}})
	if err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("writer context error mistaken for cancellation: %v", err)
	}
}

type windowsContextErrorWriter struct{}

func (windowsContextErrorWriter) Write([]byte) (int, error) { return 0, context.Canceled }

type windowsCancelWriter struct {
	cancel context.CancelFunc
	err    error
}

func (w windowsCancelWriter) Write(p []byte) (int, error) {
	w.cancel()
	if w.err != nil {
		return 0, w.err
	}
	return len(p), nil
}

func TestWindowsCleansDescendantsAfterLeaderExit(t *testing.T) {
	dir := windowsTestDir(t)
	marker := filepath.Join(dir, "survived")
	backend, err := New(Options{GracePeriod: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	command := windowsHelperCommand(t, "tree", marker)
	result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: workflow.Job{Action: command}}, engine.JobOutput{Stdout: &stdout, Stderr: &stderr})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("tree: result=%+v err=%v stderr=%s", result, err, stderr.String())
	}
	fields := strings.Fields(stdout.String())
	if len(fields) != 2 {
		t.Fatalf("tree PIDs %q", stdout.String())
	}
	pid, err := strconv.Atoi(fields[1])
	if err != nil || pid <= 0 {
		t.Fatalf("tree PID %q: %v", stdout.String(), err)
	}
	time.Sleep(2200 * time.Millisecond)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("descendant survived: marker error %v", err)
	}
}

func TestWindowsCallerCancelAfterLeaderExit(t *testing.T) {
	dir := windowsTestDir(t)
	release := filepath.Join(dir, "release")
	t.Cleanup(func() { _ = os.WriteFile(release, []byte("release"), 0600) })
	backend, err := New(Options{GracePeriod: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := windowsCancelAfterExitWriter{cancel: cancel, release: release, cancelled: make(chan struct{}), done: make(chan error, 1)}
	command := windowsHelperCommand(t, "tree", filepath.Join(dir, "survived"), "wait", release)
	result, err := backend.Execute(ctx, engine.JobInvocation{Job: workflow.Job{Action: command}}, engine.JobOutput{Stdout: writer})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("cancellation during cleanup changed completed result: result=%+v err=%v", result, err)
	}
	select {
	case <-writer.cancelled:
	default:
		t.Fatal("Execute completed before cancellation after leader exit")
	}
	select {
	case err := <-writer.done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation helper did not finish")
	}
	if _, err := os.Stat(filepath.Join(dir, "survived")); err != nil {
		t.Fatalf("descendant did not exit after cancellation: %v", err)
	}
}

type windowsCancelAfterExitWriter struct {
	cancel    context.CancelFunc
	release   string
	cancelled chan struct{}
	done      chan error
}

func (w windowsCancelAfterExitWriter) Write(p []byte) (int, error) {
	fields := strings.Fields(string(p))
	if len(fields) < 2 {
		return 0, fmt.Errorf("incomplete PID output: %q", p)
	}
	pid, err := strconv.ParseUint(fields[0], 10, 32)
	if err != nil {
		return 0, err
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return 0, err
	}
	go func() {
		defer windows.CloseHandle(handle)
		status, err := windows.WaitForSingleObject(handle, 2000)
		if err != nil || status != windows.WAIT_OBJECT_0 {
			w.done <- fmt.Errorf("wait for leader: status=%d err=%v", status, err)
			return
		}
		time.Sleep(50 * time.Millisecond)
		w.cancel()
		close(w.cancelled)
		w.done <- os.WriteFile(w.release, []byte("release"), 0600)
	}()
	return len(p), nil
}

func TestWindowsOutputDrainBounds(t *testing.T) {
	pipes, err := newOutputPipes(engine.JobOutput{Stdout: io.Discard, Stderr: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	pipes.startCopying(time.Second)
	start := time.Now()
	err = pipes.drain(50 * time.Millisecond)
	pipes.closeWriters()
	if !errors.Is(err, exec.ErrWaitDelay) || time.Since(start) > 2*time.Second {
		t.Fatalf("open pipe drain = %v in %s", err, time.Since(start))
	}
}

func TestWindowsBlockedWriterReturns(t *testing.T) {
	backend, err := New(Options{GracePeriod: 30 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	defer close(release)
	start := time.Now()
	_, err = backend.Execute(context.Background(), engine.JobInvocation{Job: workflow.Job{Action: windowsHelperCommand(t, "sleep")}}, engine.JobOutput{Stdout: windowsBlockedWriter{release}})
	if err == nil || !strings.Contains(err.Error(), "writer blocked") || time.Since(start) > 5*time.Second {
		t.Fatalf("blocked writer: %v after %s", err, time.Since(start))
	}
}

type windowsBlockedWriter struct{ release <-chan struct{} }

func (w windowsBlockedWriter) Write(p []byte) (int, error) {
	<-w.release
	return len(p), nil
}
