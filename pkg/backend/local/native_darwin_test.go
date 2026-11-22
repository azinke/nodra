//go:build darwin

package local

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
	"golang.org/x/sys/unix"
)

func processDead(pid int) (bool, string, error) {
	entries, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return false, "", fmt.Errorf("inspect child %d: %w", pid, err)
	}
	for _, entry := range entries {
		if int(entry.Proc.P_pid) == pid && entry.Proc.P_stat != darwinZombie {
			return false, fmt.Sprintf("state %d", entry.Proc.P_stat), nil
		}
	}
	return true, "", nil
}

func TestDarwinWatchAlreadyExitedRetainsLeader(t *testing.T) {
	command := exec.Command("/bin/sh", "-c", "exit 17")
	command.Env = []string{}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer command.Wait()
	pid := command.Process.Pid
	waitUntil(t, 2*time.Second, func() bool {
		zombie, err := darwinLeaderZombie(pid)
		return err == nil && zombie
	}, "leader becoming an unreaped zombie")
	watch, err := newDarwinLeaderWatch(pid)
	defer watch.close()
	if err != nil {
		t.Fatal(err)
	}
	exited, err := watch.poll()
	if err != nil || !exited {
		t.Fatalf("already-exited leader: exited=%v err=%v", exited, err)
	}
	if zombie, err := darwinLeaderZombie(pid); err != nil || !zombie {
		t.Fatalf("observer reaped leader: zombie=%v err=%v", zombie, err)
	}
	if running, err := processGroupRunning(pid); err != nil || running {
		t.Fatalf("zombie-only group: running=%v err=%v", running, err)
	}
	original := signalGroup
	defer func() { signalGroup = original }()
	signals := 0
	signalGroup = func(int, syscall.Signal) error {
		signals++
		return syscall.EPERM
	}
	run := &darwinProcessRun{pgid: pid, watch: watch}
	if !run.drained() || run.inspectErr != nil {
		t.Fatalf("zombie-only group: drained=false err=%v", run.inspectErr)
	}
	if signals != 0 {
		t.Fatalf("signaled a group already proven zombie-only: signals=%d", signals)
	}
}

func TestDarwinGroupDrainedRequiresTwoZombieSnapshots(t *testing.T) {
	inspectFailure := errors.New("inspection failed")
	tests := []struct {
		name         string
		states       []darwinGroupState
		inspectErr   error
		wantDrained  bool
		wantInspects int
	}{
		{name: "zombies", states: []darwinGroupState{darwinGroupZombies, darwinGroupZombies}, wantDrained: true, wantInspects: 2},
		{name: "running first snapshot", states: []darwinGroupState{darwinGroupRunning}, wantInspects: 1},
		{name: "unknown first snapshot", states: []darwinGroupState{darwinGroupUnknown}, wantInspects: 1},
		{name: "absent first snapshot", states: []darwinGroupState{darwinGroupAbsent}, wantInspects: 1},
		{name: "changed snapshot", states: []darwinGroupState{darwinGroupZombies, darwinGroupRunning}, wantInspects: 2},
		{name: "unknown second snapshot", states: []darwinGroupState{darwinGroupZombies, darwinGroupUnknown}, wantInspects: 2},
		{name: "inspection failure", states: []darwinGroupState{darwinGroupZombies}, inspectErr: inspectFailure, wantInspects: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			inspects := 0
			drained, err := darwinGroupDrained(42, func(int) (darwinGroupState, error) {
				state := test.states[inspects]
				inspects++
				return state, test.inspectErr
			})
			if drained != test.wantDrained || !errors.Is(err, test.inspectErr) {
				t.Fatalf("drained=%v err=%v, want drained=%v err=%v", drained, err, test.wantDrained, test.inspectErr)
			}
			if inspects != test.wantInspects {
				t.Fatalf("inspections = %d, want %d", inspects, test.wantInspects)
			}
		})
	}
}

func TestDarwinSignalPermissionErrorNeedsZombieProof(t *testing.T) {
	inspectFailure := errors.New("inspection failed")
	tests := []struct {
		name       string
		leader     bool
		leaderErr  error
		states     []darwinGroupState
		inspectErr error
		wantErr    error
	}{
		{name: "proven zombie group", leader: true, states: []darwinGroupState{darwinGroupZombies, darwinGroupZombies}},
		{name: "live leader", wantErr: syscall.EPERM},
		{name: "leader inspection failure", leaderErr: inspectFailure, wantErr: inspectFailure},
		{name: "live group", leader: true, states: []darwinGroupState{darwinGroupRunning}, wantErr: syscall.EPERM},
		{name: "unknown group", leader: true, states: []darwinGroupState{darwinGroupUnknown}, wantErr: syscall.EPERM},
		{name: "group inspection failure", leader: true, states: []darwinGroupState{darwinGroupZombies}, inspectErr: inspectFailure, wantErr: inspectFailure},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			inspects := 0
			err := confirmDarwinSignalError(42, syscall.EPERM,
				func(int) (bool, error) { return test.leader, test.leaderErr },
				func(int) (darwinGroupState, error) {
					state := test.states[inspects]
					inspects++
					return state, test.inspectErr
				})
			if (test.wantErr == nil && err != nil) || (test.wantErr != nil && !errors.Is(err, test.wantErr)) {
				t.Fatalf("error = %v, want %v", err, test.wantErr)
			}
		})
	}
}

func TestDarwinRapidExitDoesNotMissKqueueRegistration(t *testing.T) {
	backend, err := New(Options{GracePeriod: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		job := workflow.Job{ID: "rapid", Action: workflow.Command{Path: "/bin/sh", Args: []string{"-c", "exit 23"}}}
		result, err := executeWithin(t, 3*time.Second, backend, job, engine.JobOutput{})
		if err != nil || result.ExitCode != 23 {
			t.Fatalf("iteration %d: result=%+v err=%v", i, result, err)
		}
	}
}

func TestDarwinForegroundExitBeforeDeadlineIsNotCleanupTimeout(t *testing.T) {
	grace := 400 * time.Millisecond
	backend, err := New(Options{GracePeriod: grace})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	job := workflow.Job{ID: "foreground-exit", Action: workflow.Command{
		Path: "/bin/sh", Args: []string{"-c", `trap "" TERM; /bin/sleep 30 >/dev/null 2>&1 & echo $!; exit 0`},
		Timeout: 200 * time.Millisecond,
	}}
	start := time.Now()
	result, err := executeWithin(t, 3*time.Second, backend, job, engine.JobOutput{Stdout: &stdout})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("foreground exited before deadline: result=%+v err=%v", result, err)
	}
	if elapsed := time.Since(start); elapsed < grace-40*time.Millisecond {
		t.Fatalf("TERM-resistant background did not receive grace beyond the action deadline: %s", elapsed)
	}
	assertProcessDead(t, strings.TrimSpace(stdout.String()))
}

func TestDarwinCleanupSignalsOnlyWhileLeaderRetained(t *testing.T) {
	backend, err := New(Options{GracePeriod: 35 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	original := signalGroup
	defer func() { signalGroup = original }()
	var signals int
	signalGroup = func(pgid int, signal syscall.Signal) error {
		info, err := unix.SysctlKinfoProc("kern.proc.pid", pgid)
		if err != nil || int(info.Proc.P_pid) != pgid {
			t.Errorf("signal %v after leader %d was reaped: info=%+v err=%v", signal, pgid, info, err)
			return errors.New("leader not retained")
		}
		signals++
		return original(pgid, signal)
	}
	var stdout bytes.Buffer
	job := workflow.Job{ID: "pin", Action: workflow.Command{
		Path: "/bin/sh", Args: []string{"-c", `/bin/sh -c 'trap "" TERM; exec /bin/sleep 30' >/dev/null 2>&1 & echo $!; exit 19`},
	}}
	result, err := executeWithin(t, 3*time.Second, backend, job, engine.JobOutput{Stdout: &stdout})
	if err != nil || result.ExitCode != 19 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if signals == 0 {
		t.Fatal("no cleanup signals sent")
	}
	assertProcessDead(t, strings.TrimSpace(stdout.String()))
}

// The Go helper supplies a real native three-generation process tree. The
// child ignores TERM before launching sleep, which inherits that disposition.
func TestDarwinProcessHelper(t *testing.T) {
	separator := -1
	for i, arg := range os.Args {
		if arg == "--" {
			separator = i
			break
		}
	}
	if separator < 0 || len(os.Args) <= separator+1 {
		return
	}
	switch os.Args[separator+1] {
	case "tree":
		executable, err := os.Executable()
		if err != nil {
			os.Exit(80)
		}
		child := exec.Command(executable, "-test.run=^TestDarwinProcessHelper$", "--", "child")
		child.Env = []string{}
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			os.Exit(81)
		}
		_ = child.Wait()
		os.Exit(0)
	case "child":
		signal.Ignore(syscall.SIGTERM)
		leaf := exec.Command("/bin/sleep", "30")
		leaf.Env = []string{}
		if err := leaf.Start(); err != nil {
			os.Exit(82)
		}
		fmt.Printf("%d %d %d\n", os.Getppid(), os.Getpid(), leaf.Process.Pid)
		_ = leaf.Wait()
		os.Exit(0)
	}
}

type darwinTreeWriter struct {
	once   sync.Once
	ready  chan []string
	cancel context.CancelFunc
}

func (writer *darwinTreeWriter) Write(data []byte) (int, error) {
	fields := strings.Fields(string(data))
	if len(fields) >= 3 {
		writer.once.Do(func() {
			writer.ready <- fields[:3]
			writer.cancel()
		})
	}
	return len(data), nil
}

func TestDarwinNativeTreeCancellationHonorsGrace(t *testing.T) {
	grace := 120 * time.Millisecond
	backend, err := New(Options{GracePeriod: grace})
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &darwinTreeWriter{ready: make(chan []string, 1), cancel: cancel}
	job := workflow.Job{ID: "native-tree", Action: workflow.Command{
		Path: executable, Args: []string{"-test.run=^TestDarwinProcessHelper$", "--", "tree"},
	}}
	done := make(chan error, 1)
	go func() {
		_, err := backend.Execute(ctx, engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: writer})
		done <- err
	}()
	var pids []string
	select {
	case pids = <-writer.ready:
	case <-time.After(4 * time.Second):
		t.Fatal("native helper tree did not become ready")
	}
	start := time.Now()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation error = %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("native helper tree cancellation hung")
	}
	if elapsed := time.Since(start); elapsed < grace-25*time.Millisecond {
		t.Fatalf("TERM-resistant tree did not receive grace: %s", elapsed)
	}
	for _, pid := range pids {
		assertProcessDead(t, pid)
	}
}

func TestDarwinWorkspacePATHAndStreams(t *testing.T) {
	dir, err := os.MkdirTemp(".", ".darwin-local-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	dir, err = filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(bin, "native-command")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s:%s' \"$EXPLICIT\" \"$PWD\"\nprintf 'stderr' >&2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	backend, err := New(Options{Workspace: dir, Environment: map[string]string{"PATH": "bin", "EXPLICIT": "base"}})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	job := workflow.Job{ID: "path", Action: workflow.Command{Path: "native-command", Env: map[string]string{"EXPLICIT": "override"}}}
	result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: &stdout, Stderr: &stderr})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if stdout.String() != "override:"+dir || stderr.String() != "stderr" {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	path, err := findExecutable("native-command", map[string]string{"PATH": ""}, bin)
	if err != nil || path != script {
		t.Fatalf("empty PATH entry: path=%q err=%v", path, err)
	}
	if _, err := findExecutable("sh", map[string]string{"PATH": ""}, bin); err == nil {
		t.Fatal("explicit empty PATH unexpectedly used parent/default PATH")
	}
	stdout.Reset()
	stderr.Reset()
	job.Action.Dir = "bin"
	job.Action.Env["PATH"] = ""
	result, err = backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: &stdout, Stderr: &stderr})
	if err != nil || result.ExitCode != 0 || stdout.String() != "override:"+bin || stderr.String() != "stderr" {
		t.Fatalf("execute with explicitly empty PATH: result=%+v stdout=%q stderr=%q err=%v", result, stdout.String(), stderr.String(), err)
	}
}

type darwinBlockedWriter struct {
	release chan struct{}
}

func (writer darwinBlockedWriter) Write(data []byte) (int, error) {
	<-writer.release
	return len(data), nil
}

func TestDarwinBlockedOutputStopsRunningChildWithoutTimeout(t *testing.T) {
	backend, err := New(Options{GracePeriod: 25 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	defer close(release)
	job := workflow.Job{ID: "blocked", Action: workflow.Command{
		Path: "/bin/sh", Args: []string{"-c", "while :; do printf 'output'; done"},
	}}
	_, err = executeWithin(t, 4*time.Second, backend, job, engine.JobOutput{Stdout: darwinBlockedWriter{release: release}})
	if err == nil || !strings.Contains(err.Error(), "output writer blocked") || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked writer must be a bounded infrastructure error: %v", err)
	}
}

func TestDarwinShortOutputWriteIsInfrastructureFailure(t *testing.T) {
	backend, err := New(Options{GracePeriod: 25 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{ID: "short-write", Action: workflow.Command{Path: "/bin/echo", Args: []string{"output"}}}
	_, err = executeWithin(t, 3*time.Second, backend, job, engine.JobOutput{Stdout: darwinShortWriter{}})
	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short output write = %v", err)
	}
}

type darwinShortWriter struct{}

func (darwinShortWriter) Write(data []byte) (int, error) { return len(data) - 1, nil }
