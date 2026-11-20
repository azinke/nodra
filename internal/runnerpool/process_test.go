package runnerpool

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/filelock"
)

func processRequest() Request {
	return Request{
		Runner: "process-runner", Concurrency: 1, Pool: "process-pool",
		Capacity: Budget{CPU: 100, Memory: 100}, Reservation: Budget{CPU: 100, Memory: 100},
		Exclusive: []string{"gpu:0"}, RunID: "process-run", JobID: "process-job", Attempt: 1,
	}
}

func helperFail(err error) {
	fmt.Fprintf(os.Stderr, "helper failed: %v\n", err)
	os.Exit(2)
}

func helperSend(message string) {
	if _, err := fmt.Fprintln(os.Stdout, message); err != nil {
		helperFail(err)
	}
}

func helperReceive() byte {
	var data [1]byte
	if _, err := io.ReadFull(os.Stdin, data[:]); err != nil {
		helperFail(err)
	}
	return data[0]
}

// This test is also the subprocess entry point; it intentionally exits without
// running cleanup in the crash/exit modes.
func TestLeaseProcessHelper(t *testing.T) {
	mode := os.Getenv("NODRA_RUNNERPOOL_HELPER")
	if mode == "" {
		return
	}
	root := os.Getenv("NODRA_RUNNERPOOL_ROOT")
	a, err := New(root)
	if err != nil {
		helperFail(err)
	}
	switch mode {
	case "transaction":
		dir, err := openStateDir(root)
		if err != nil {
			helperFail(err)
		}
		lock, err := dir.openLock(transactionName)
		if err != nil {
			helperFail(err)
		}
		locked, err := filelock.Try(lock)
		if err != nil || !locked {
			helperFail(fmt.Errorf("hold transaction lock: locked=%v err=%v", locked, err))
		}
		helperSend("locked")
		if helperReceive() != 'R' {
			helperFail(errors.New("unexpected transaction command"))
		}
		if err := errors.Join(closeFile(lock, "test transaction lock"), dir.close()); err != nil {
			helperFail(err)
		}
		os.Exit(0)
	case "kill", "exit":
		lease, ok, err := a.TryAcquire(context.Background(), processRequest())
		if err != nil || !ok {
			helperFail(fmt.Errorf("acquire: ok=%v err=%v", ok, err))
		}
		helperSend("acquired " + lease.ID())
		if mode == "exit" {
			os.Exit(0)
		}
		helperReceive()
		os.Exit(0)
	case "contend":
		req := testRequest()
		req.Runner, req.Concurrency, req.Pool = "parallel-runner", 100, "parallel-pool"
		req.Capacity, req.Reservation = Budget{CPU: 2, Memory: 2}, Budget{CPU: 1, Memory: 1}
		req.JobID = "job-" + os.Getenv("NODRA_RUNNERPOOL_WORKER")
		helperSend("ready")
		if helperReceive() != 'S' {
			helperFail(errors.New("unexpected start command"))
		}
		deadline := time.Now().Add(2 * time.Second)
		for {
			lease, ok, err := a.TryAcquire(context.Background(), req)
			if err != nil {
				helperFail(err)
			}
			if ok {
				helperSend("acquired " + lease.ID())
				if helperReceive() != 'R' {
					helperFail(errors.New("unexpected release command"))
				}
				if err := lease.Release(context.Background()); err != nil {
					helperFail(err)
				}
				os.Exit(0)
			}
			if time.Now().After(deadline) {
				helperSend("blocked")
				os.Exit(0)
			}
			time.Sleep(5 * time.Millisecond)
		}
	default:
		helperFail(fmt.Errorf("unknown helper mode %q", mode))
	}
}

type childProcess struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	output *bufio.Reader
	stderr bytes.Buffer
	waited bool
}

func startHelper(t *testing.T, root, mode, worker string) *childProcess {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := &childProcess{cmd: exec.Command(executable, "-test.run=^TestLeaseProcessHelper$", "-test.count=1")}
	child.cmd.Env = append(os.Environ(),
		"NODRA_RUNNERPOOL_HELPER="+mode,
		"NODRA_RUNNERPOOL_ROOT="+root,
		"NODRA_RUNNERPOOL_WORKER="+worker,
	)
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
			if err := child.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("kill test helper: %v", err)
			}
			_ = child.cmd.Wait()
			child.waited = true
		}
		if err := child.input.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Errorf("close helper input: %v", err)
		}
	})
	return child
}

func (child *childProcess) line(t *testing.T) string {
	t.Helper()
	type result struct {
		line string
		err  error
	}
	read := make(chan result, 1)
	go func() {
		line, err := child.output.ReadString('\n')
		read <- result{line: strings.TrimSuffix(line, "\n"), err: err}
	}()
	select {
	case result := <-read:
		if result.err != nil {
			t.Fatalf("read helper response: %v", result.err)
		}
		return result.line
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for helper response")
		return ""
	}
}

func (child *childProcess) send(t *testing.T, command byte) {
	t.Helper()
	if _, err := child.input.Write([]byte{command}); err != nil {
		t.Fatalf("send helper command: %v", err)
	}
}

func (child *childProcess) wait(t *testing.T, killed bool) {
	t.Helper()
	err := child.cmd.Wait()
	child.waited = true
	if killed {
		if err == nil {
			t.Fatalf("killed helper exited successfully: %s", child.stderr.String())
		}
		return
	}
	if err != nil {
		t.Fatalf("helper exit: %v: %s", err, child.stderr.String())
	}
}

func assertProcessReservationsBlock(t *testing.T, a *Allocator) {
	t.Helper()
	req := processRequest()
	req.Runner, req.Exclusive = "another-runner", nil
	req.Reservation = Budget{CPU: 1, Memory: 1}
	expectBlocked(t, a, req)

	req = processRequest()
	req.Pool, req.Exclusive = "another-pool", nil
	req.Reservation = Budget{CPU: 1, Memory: 1}
	expectBlocked(t, a, req)

	req = processRequest()
	req.Runner, req.Pool = "device-runner", "device-pool"
	req.Reservation = Budget{CPU: 1, Memory: 1}
	expectBlocked(t, a, req)

	req = processRequest()
	req.Runner, req.Exclusive = "another-runner", nil
	req.Capacity.CPU++
	req.Reservation = Budget{CPU: 1, Memory: 1}
	if _, ok, err := a.TryAcquire(context.Background(), req); err == nil || ok || !strings.Contains(err.Error(), "capacity") {
		t.Fatalf("process pool mismatch: ok=%v err=%v", ok, err)
	}
}

func TestProcessExitAndCrashRemainReserved(t *testing.T) {
	for _, mode := range []string{"exit", "kill"} {
		t.Run(mode, func(t *testing.T) {
			root := testRoot(t)
			a := testAllocator(t, root)
			child := startHelper(t, root, mode, "")
			line := child.line(t)
			id := strings.TrimPrefix(line, "acquired ")
			if line == id || !validID(id) {
				t.Fatalf("unexpected helper response %q", line)
			}
			if mode == "kill" {
				records := mustList(t, a)
				if len(records) != 1 || records[0].ID != id || !records[0].Active {
					t.Fatalf("live subprocess owner: %+v", records)
				}
				if err := a.Recover(context.Background(), id); err == nil || !strings.Contains(err.Error(), "active") {
					t.Fatalf("recovered active subprocess: %v", err)
				}
				assertProcessReservationsBlock(t, a)
				if err := child.cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				child.wait(t, true)
			} else {
				child.wait(t, false)
			}
			records := mustList(t, a)
			if len(records) != 1 || records[0].ID != id || records[0].Active {
				t.Fatalf("process exit did not quarantine: %+v", records)
			}
			assertProcessReservationsBlock(t, a)
			if err := a.Recover(context.Background(), id); err != nil {
				t.Fatalf("recover stopped owner: %v", err)
			}
			lease := mustAcquire(t, a, processRequest())
			mustRelease(t, lease)
		})
	}
}

func TestTryAcquireDoesNotWaitForAnotherProcessTransaction(t *testing.T) {
	root := testRoot(t)
	a := testAllocator(t, root)
	req := testRequest()
	first := mustAcquire(t, a, req)
	before, err := os.ReadFile(filepath.Join(root, ledgerName))
	if err != nil {
		t.Fatal(err)
	}
	child := startHelper(t, root, "transaction", "")
	if response := child.line(t); response != "locked" {
		t.Fatalf("unexpected helper response %q", response)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	started := time.Now()
	lease, ok, err := a.TryAcquire(ctx, req)
	cancel()
	if lease != nil || ok || err != nil || time.Since(started) > time.Second {
		t.Fatalf("try acquire waited for another process: lease=%v ok=%v err=%v", lease, ok, err)
	}
	after, err := os.ReadFile(filepath.Join(root, ledgerName))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("busy transaction created a partial reservation: %v", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, err = a.List(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("list did not honor deadline: %v", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
	err = first.Release(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("release did not honor deadline: %v", err)
	}
	child.send(t, 'R')
	child.wait(t, false)
	if records := mustList(t, a); len(records) != 1 || !records[0].Active {
		t.Fatalf("busy/canceled operations changed lease: %+v", records)
	}
	second := mustAcquire(t, a, req)
	mustRelease(t, first)
	mustRelease(t, second)
}

func TestConcurrentProcessesCannotOvercommit(t *testing.T) {
	root := testRoot(t)
	a := testAllocator(t, root)
	const workers = 8
	children := make([]*childProcess, workers)
	for i := range children {
		children[i] = startHelper(t, root, "contend", fmt.Sprint(i))
		if response := children[i].line(t); response != "ready" {
			t.Fatalf("unexpected helper response %q", response)
		}
	}
	for _, child := range children {
		child.send(t, 'S')
	}
	var admitted []*childProcess
	for _, child := range children {
		response := child.line(t)
		switch {
		case strings.HasPrefix(response, "acquired ") && validID(strings.TrimPrefix(response, "acquired ")):
			admitted = append(admitted, child)
		case response == "blocked":
		default:
			t.Fatalf("unexpected acquisition response %q", response)
		}
	}
	if len(admitted) != 2 {
		t.Fatalf("admitted %d processes; want capacity 2", len(admitted))
	}
	records := mustList(t, a)
	if len(records) != 2 || !records[0].Active || !records[1].Active {
		t.Fatalf("wrong parallel process ledger: %+v", records)
	}
	for _, child := range admitted {
		child.send(t, 'R')
	}
	for _, child := range children {
		child.wait(t, false)
	}
	if records := mustList(t, a); len(records) != 0 {
		t.Fatalf("released process records remain: %+v", records)
	}
}
