package runnerpool

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/filelock"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func coordinationTestRoot(t *testing.T) string {
	t.Helper()
	if !filesystemSupported {
		t.Skip("durable coordination requires Linux filesystem support")
	}
	path, err := os.MkdirTemp(".", ".coordination-test-")
	if err != nil {
		t.Fatal(err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(path); err != nil {
			t.Error(err)
		}
	})
	return path
}

func TestCoordinationProcessHelper(t *testing.T) {
	mode := os.Getenv("NODRA_COORDINATION_HELPER")
	if mode == "" {
		return
	}
	coordination, err := NewCoordination(os.Getenv("NODRA_COORDINATION_ROOT"))
	if err != nil {
		helperFail(err)
	}
	var release func() error
	switch mode {
	case "resource":
		lease, ok, err := coordination.TryAcquireResource(context.Background(), "project", "deploy")
		if err != nil || !ok {
			helperFail(errors.Join(err, errors.New("resource not acquired")))
		}
		release = lease.Release
	case "run":
		release, err = coordination.RegisterRun(context.Background(), "project",
			engine.SupersessionContext{Ref: "refs/heads/main", Commit: strings.Repeat("a", 40)},
			workflow.AutoCancelPolicy{OnNewCommit: workflow.AutoCancelInterruptible},
			func() { helperSend("canceled") }, helperFail)
		if err != nil {
			helperFail(err)
		}
	default:
		helperFail(errors.New("unknown coordination helper"))
	}
	helperSend("ready")
	if helperReceive() != 'R' {
		helperFail(errors.New("unexpected coordination helper command"))
	}
	if err := release(); err != nil {
		helperFail(err)
	}
	os.Exit(0)
}

func startCoordinationHelper(t *testing.T, root, mode string) *childProcess {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := &childProcess{cmd: exec.Command(executable, "-test.run=^TestCoordinationProcessHelper$", "-test.count=1")}
	child.cmd.Env = append(os.Environ(), "NODRA_COORDINATION_HELPER="+mode, "NODRA_COORDINATION_ROOT="+root)
	child.cmd.Stderr = &child.stderr
	child.input, err = child.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := child.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	child.output = bufio.NewReader(output)
	if err := child.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !child.waited {
			_ = child.cmd.Process.Kill()
			_ = child.cmd.Wait()
		}
		_ = child.input.Close()
	})
	if got := child.line(t); got != "ready" {
		t.Fatalf("helper = %q", got)
	}
	return child
}

func TestCoordinationResourceAcrossProcessesAndCrashRecovery(t *testing.T) {
	root := coordinationTestRoot(t)
	child := startCoordinationHelper(t, root, "resource")
	coordination, _ := NewCoordination(root)
	ctx := context.Background()
	if _, ok, err := coordination.TryAcquireResource(ctx, "project", "deploy"); err != nil || ok {
		t.Fatalf("cross-process resource exclusion: ok=%v err=%v", ok, err)
	}
	for _, names := range [][2]string{{"other-project", "deploy"}, {"project", "other-group"}} {
		lease, ok, err := coordination.TryAcquireResource(ctx, names[0], names[1])
		if err != nil || !ok {
			t.Fatalf("namespace isolation: ok=%v err=%v", ok, err)
		}
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
	}
	// A group lease does not reserve the real runner's concurrency or budget.
	runner, ok, err := coordination.allocator.TryAcquire(ctx, processRequest())
	if err != nil || !ok {
		t.Fatalf("runner admission consumed by group: ok=%v err=%v", ok, err)
	}
	if err := runner.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := child.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	child.wait(t, true)
	if _, ok, err := coordination.TryAcquireResource(ctx, "project", "deploy"); err != nil || ok {
		t.Fatalf("crashed job must retain reservation until recovery: ok=%v err=%v", ok, err)
	}
	records, err := coordination.allocator.List(ctx)
	if err != nil || len(records) != 1 || records[0].Active || !strings.HasPrefix(records[0].Runner, "resource-group:") {
		t.Fatalf("orphan group records = %#v, %v", records, err)
	}
	if err := coordination.allocator.Recover(ctx, records[0].ID); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := coordination.TryAcquireResource(ctx, "project", "deploy")
	if err != nil || !ok {
		t.Fatalf("resource after recovery: ok=%v err=%v", ok, err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestCoordinationSupersessionAcrossProcessesRequiresChangedCommit(t *testing.T) {
	root := coordinationTestRoot(t)
	child := startCoordinationHelper(t, root, "run")
	coordination, _ := NewCoordination(root)
	ctx := context.Background()
	register := func(scope, ref, commit string, newer bool) {
		t.Helper()
		closeRun, err := coordination.RegisterRun(ctx, scope,
			engine.SupersessionContext{Ref: ref, Commit: commit, NewCommit: newer},
			workflow.AutoCancelPolicy{}, func() {}, func(err error) { t.Error(err) })
		if err != nil {
			t.Fatal(err)
		}
		if err := closeRun(); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []struct {
		scope, ref, commit string
		newer              bool
	}{
		{"project", "refs/heads/main", strings.Repeat("a", 40), true},
		{"project", "refs/heads/main", strings.Repeat("A", 40), true},
		{"other-project", "refs/heads/main", strings.Repeat("b", 40), true},
		{"project", "refs/heads/other", strings.Repeat("b", 40), true},
		{"project", "refs/heads/main", strings.Repeat("b", 40), false},
	} {
		register(item.scope, item.ref, item.commit, item.newer)
		err := coordination.allocator.transaction(ctx, false, func(dir *stateDir) error {
			state, err := readCoordinatedRuns(dir)
			if err == nil && (len(state.Runs) != 1 || state.Runs[0].Canceled) {
				return errors.New("unchanged commit/ref or unrelated run canceled older run")
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	register("project", "refs/heads/main", strings.Repeat("b", 40), true)
	if got := child.line(t); got != "canceled" {
		t.Fatalf("supersession notification = %q", got)
	}
	child.send(t, 'R')
	child.wait(t, false)
}

func TestCoordinationDisabledPolicyAndCanceledRegistration(t *testing.T) {
	root := coordinationTestRoot(t)
	first, _ := NewCoordination(root)
	second, _ := NewCoordination(root)
	notify := make(chan struct{}, 1)
	closeOld, err := first.RegisterRun(context.Background(), "project",
		engine.SupersessionContext{Ref: "main", Commit: strings.Repeat("a", 40)},
		workflow.AutoCancelPolicy{OnNewCommit: workflow.AutoCancelNone},
		func() { notify <- struct{}{} }, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}

	closeNew, err := second.RegisterRun(context.Background(), "project",
		engine.SupersessionContext{Ref: "main", Commit: strings.Repeat("b", 40), NewCommit: true},
		workflow.AutoCancelPolicy{}, func() {}, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-notify:
		t.Fatal("none policy was canceled")
	case <-time.After(60 * time.Millisecond):
	}
	if err := errors.Join(closeOld(), closeNew()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := first.RegisterRun(ctx, "project", engine.SupersessionContext{Ref: "main", Commit: strings.Repeat("b", 40)}, workflow.AutoCancelPolicy{}, func() {}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled registration = %v", err)
	}
	if _, err := first.RegisterRun(context.Background(), "project", engine.SupersessionContext{Ref: "main", Commit: strings.Repeat("a", 32), NewCommit: true}, workflow.AutoCancelPolicy{}, func() {}, nil); err == nil {
		t.Fatal("random run identity accepted as superseding Git commit")
	}
}

func TestCoordinationPollingSharesTransactionLock(t *testing.T) {
	root := coordinationTestRoot(t)
	coordination, err := NewCoordination(root)
	if err != nil {
		t.Fatal(err)
	}
	notified := make(chan struct{}, 1)
	closeRun, err := coordination.RegisterRun(context.Background(), "project",
		engine.SupersessionContext{Ref: "main", Commit: strings.Repeat("a", 40)},
		workflow.AutoCancelPolicy{OnNewCommit: workflow.AutoCancelInterruptible},
		func() { notified <- struct{}{} }, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := closeRun(); err != nil {
			t.Error(err)
		}
	}()
	err = func() (err error) {
		dir, err := openStateDir(root)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, dir.close()) }()
		lock, err := transactionLock(context.Background(), dir, false)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, closeFile(lock, "test transaction lock")) }()
		state, err := readCoordinatedRuns(dir)
		if err != nil {
			return err
		}
		state.Runs[0].Canceled = true
		if err := writeCoordinatedRuns(dir, state); err != nil {
			return err
		}
		shared, err := filelock.Shared(lock)
		if err != nil || !shared {
			return errors.Join(err, errors.New("failed to hold shared transaction lock"))
		}
		select {
		case <-notified:
			return nil
		case <-time.After(time.Second):
			return errors.New("supersession polling blocked on a shared transaction lock")
		}
	}()
	if err != nil {
		t.Fatal(err)
	}
}

func TestCoordinationCrashedRunRegistrationIsPruned(t *testing.T) {
	root := coordinationTestRoot(t)
	child := startCoordinationHelper(t, root, "run")
	if err := child.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	child.wait(t, true)
	coordination, _ := NewCoordination(root)
	closeRun, err := coordination.RegisterRun(context.Background(), "project",
		engine.SupersessionContext{Ref: "refs/heads/main", Commit: strings.Repeat("b", 40), NewCommit: true},
		workflow.AutoCancelPolicy{OnNewCommit: workflow.AutoCancelInterruptible}, func() {}, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	if err := coordination.allocator.transaction(context.Background(), false, func(dir *stateDir) error {
		state, err := readCoordinatedRuns(dir)
		if err == nil && (len(state.Runs) != 1 || state.Runs[0].Canceled) {
			return errors.New("crashed registration was retained or canceled a new run")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := closeRun(); err != nil {
		t.Fatal(err)
	}
}
