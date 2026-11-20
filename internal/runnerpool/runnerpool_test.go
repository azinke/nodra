package runnerpool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/filelock"
)

var (
	_ func(string) (*Allocator, error)                                 = New
	_ func(*Allocator, context.Context, Request) (*Lease, bool, error) = (*Allocator).TryAcquire
	_ func(*Allocator, context.Context) ([]Record, error)              = (*Allocator).List
	_ func(*Allocator, context.Context, string) error                  = (*Allocator).Recover
	_ func(*Lease, context.Context) error                              = (*Lease).Release
	_ func(*Lease) error                                               = (*Lease).Quarantine
	_ func(*Lease) string                                              = (*Lease).ID
)

func TestFailedAdmissionReportsPublishedLease(t *testing.T) {
	root := testRoot(t)
	a := testAllocator(t, root)
	syncFailure := errors.New("injected ledger sync failure")
	original := syncLedgerDirectory
	defer func() { syncLedgerDirectory = original }()
	calls := 0
	syncLedgerDirectory = func(dir *stateDir) error {
		calls++
		if calls == 2 {
			return syncFailure
		}
		return dir.sync()
	}
	lease, available, err := a.TryAcquire(context.Background(), testRequest())
	if lease != nil || available || !errors.Is(err, syncFailure) {
		t.Fatalf("unexpected admission result: %v %v %v", lease, available, err)
	}
	records, listErr := a.List(context.Background())
	if listErr != nil || len(records) != 1 || records[0].Active || !strings.Contains(err.Error(), records[0].ID) {
		t.Fatalf("published lease was not reported: %#v %v, admission: %v", records, listErr, err)
	}
	if err := a.Recover(context.Background(), records[0].ID); err != nil {
		t.Fatalf("recover unstarted allocation: %v", err)
	}
}

func testRoot(t *testing.T) string {
	t.Helper()
	if !filesystemSupported {
		t.Skip("durable runner pool filesystem is unsupported")
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	id, err := randomID()
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(cwd, ".runnerpool-test-"+id)
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(parent); err != nil {
			t.Errorf("remove test state: %v", err)
		}
	})
	return filepath.Join(parent, "state")
}

func testAllocator(t *testing.T, root string) *Allocator {
	t.Helper()
	a, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func testRequest() Request {
	return Request{
		Runner: "runner", Concurrency: 4, Pool: "pool",
		Capacity: Budget{CPU: 2000, Memory: 2000}, Reservation: Budget{CPU: 500, Memory: 500},
		RunID: "run", JobID: "job", Attempt: 1,
	}
}

func mustAcquire(t *testing.T, a *Allocator, req Request) *Lease {
	t.Helper()
	lease, ok, err := a.TryAcquire(context.Background(), req)
	if err != nil || !ok || lease == nil {
		t.Fatalf("acquire: lease=%v ok=%v err=%v", lease, ok, err)
	}
	if !validID(lease.ID()) {
		t.Fatalf("invalid lease ID %q", lease.ID())
	}
	t.Cleanup(func() {
		if err := lease.Quarantine(); err != nil {
			t.Errorf("close test lease: %v", err)
		}
	})
	return lease
}

func expectBlocked(t *testing.T, a *Allocator, req Request) {
	t.Helper()
	lease, ok, err := a.TryAcquire(context.Background(), req)
	if lease != nil || ok || err != nil {
		t.Fatalf("expected contention, got lease=%v ok=%v err=%v", lease, ok, err)
	}
}

func mustRelease(t *testing.T, lease *Lease) {
	t.Helper()
	if err := lease.Release(context.Background()); err != nil {
		t.Fatalf("release %s: %v", lease.ID(), err)
	}
}

func mustList(t *testing.T, a *Allocator) []Record {
	t.Helper()
	records, err := a.List(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return records
}

func TestNewAndValidationAreLazy(t *testing.T) {
	if _, err := New("relative/state"); err == nil {
		t.Fatal("accepted relative state root")
	}
	if _, err := New(string(filepath.Separator)); err == nil {
		t.Fatal("accepted filesystem root")
	}
	root := testRoot(t)
	a := testAllocator(t, root)
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("New touched state root: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.List(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled list: %v", err)
	}
	cases := map[string]func(*Request){
		"empty runner":        func(r *Request) { r.Runner = "" },
		"whitespace runner":   func(r *Request) { r.Runner = " runner" },
		"control pool":        func(r *Request) { r.Pool = "pool\nother" },
		"invalid utf8":        func(r *Request) { r.RunID = string([]byte{0xff}) },
		"empty job":           func(r *Request) { r.JobID = "" },
		"large identity":      func(r *Request) { r.JobID = strings.Repeat("x", maxIdentityBytes+1) },
		"zero concurrency":    func(r *Request) { r.Concurrency = 0 },
		"negative attempt":    func(r *Request) { r.Attempt = -1 },
		"zero attempt":        func(r *Request) { r.Attempt = 0 },
		"zero capacity":       func(r *Request) { r.Capacity.CPU = 0 },
		"negative capacity":   func(r *Request) { r.Capacity.Memory = -1 },
		"zero reservation":    func(r *Request) { r.Reservation.Memory = 0 },
		"negative request":    func(r *Request) { r.Reservation.CPU = -1 },
		"oversized cpu":       func(r *Request) { r.Reservation.CPU = r.Capacity.CPU + 1 },
		"oversized memory":    func(r *Request) { r.Reservation.Memory = r.Capacity.Memory + 1 },
		"empty device":        func(r *Request) { r.Exclusive = []string{""} },
		"invalid device":      func(r *Request) { r.Exclusive = []string{"gpu\x00"} },
		"duplicate devices":   func(r *Request) { r.Exclusive = []string{"gpu", "gpu"} },
		"too many devices":    func(r *Request) { r.Exclusive = make([]string, maxDevices+1) },
		"trailing whitespace": func(r *Request) { r.JobID = "job " },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := testRequest()
			mutate(&req)
			lease, ok, err := a.TryAcquire(context.Background(), req)
			if err == nil || ok || lease != nil {
				t.Fatalf("invalid request admitted: lease=%v ok=%v err=%v", lease, ok, err)
			}
		})
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("validation or cancellation touched state: %v", err)
	}

	records := mustList(t, a)
	if len(records) != 0 {
		t.Fatalf("missing state is not empty: %+v", records)
	}
	info, err := os.Stat(root)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("state directory mode: info=%v err=%v", info, err)
	}
	lockInfo, err := os.Stat(filepath.Join(root, transactionName))
	if err != nil || lockInfo.Mode().Perm() != 0600 {
		t.Fatalf("transaction lock mode: info=%v err=%v", lockInfo, err)
	}
}

func TestPoolCapacityAndConfiguration(t *testing.T) {
	root := testRoot(t)
	a, b := testAllocator(t, root), testAllocator(t, root)
	first := testRequest()
	first.Reservation = Budget{CPU: 1200, Memory: 1000}
	lease1 := mustAcquire(t, a, first)

	second := testRequest()
	second.Runner = "another runner"
	second.JobID = "other"
	second.Reservation = Budget{CPU: 900, Memory: 500}
	before, err := os.ReadFile(filepath.Join(root, ledgerName))
	if err != nil {
		t.Fatal(err)
	}
	expectBlocked(t, b, second)
	second.Reservation = Budget{CPU: 800, Memory: 1001}
	expectBlocked(t, b, second)
	after, err := os.ReadFile(filepath.Join(root, ledgerName))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("contention changed ledger: %v", err)
	}
	second.Reservation = Budget{CPU: 800, Memory: 1000}
	lease2 := mustAcquire(t, b, second)
	for _, record := range mustList(t, a) {
		if !record.Active {
			t.Fatalf("owner incorrectly reported inactive: %+v", record)
		}
	}

	mismatch := second
	mismatch.Capacity.CPU++
	if lease, ok, err := b.TryAcquire(context.Background(), mismatch); err == nil || ok || lease != nil ||
		!strings.Contains(err.Error(), "capacity") {
		t.Fatalf("capacity mismatch: lease=%v ok=%v err=%v", lease, ok, err)
	}
	mismatch = first
	mismatch.Pool = "different-pool"
	mismatch.Concurrency++
	if lease, ok, err := b.TryAcquire(context.Background(), mismatch); err == nil || ok || lease != nil ||
		!strings.Contains(err.Error(), "concurrency") {
		t.Fatalf("concurrency mismatch: lease=%v ok=%v err=%v", lease, ok, err)
	}

	mustRelease(t, lease1)
	mustRelease(t, lease2)
	updated := first
	updated.Capacity = Budget{CPU: 3000, Memory: 3000}
	updated.Concurrency = 1
	updatedLease := mustAcquire(t, b, updated)
	mustRelease(t, updatedLease)
	if records := mustList(t, a); len(records) != 0 {
		t.Fatalf("released records remain: %+v", records)
	}
}

func TestRunnerConcurrencyAcrossPools(t *testing.T) {
	a := testAllocator(t, testRoot(t))
	req := testRequest()
	req.Concurrency = 2
	first := mustAcquire(t, a, req)
	req.Pool = "second pool"
	req.JobID = "second job"
	second := mustAcquire(t, a, req)
	req.Pool = "third pool"
	req.JobID = "third job"
	expectBlocked(t, a, req)
	changed := req
	changed.Concurrency = 3
	if _, ok, err := a.TryAcquire(context.Background(), changed); err == nil || ok ||
		!strings.Contains(err.Error(), "concurrency") {
		t.Fatalf("runner config mismatch: ok=%v err=%v", ok, err)
	}
	mustRelease(t, first)
	third := mustAcquire(t, a, req)
	mustRelease(t, second)
	mustRelease(t, third)
}

func TestExclusiveDevicesAreGlobalAndNotPartiallyReserved(t *testing.T) {
	a := testAllocator(t, testRoot(t))
	req := testRequest()
	req.Exclusive = []string{"/dev/gpu0"}
	first := mustAcquire(t, a, req)
	req.Exclusive[0] = "/dev/changed"
	records := mustList(t, a)
	if len(records) != 1 || records[0].Exclusive[0] != "/dev/gpu0" {
		t.Fatalf("caller modified persisted device: %+v", records)
	}
	records[0].Exclusive[0] = "changed"
	if got := mustList(t, a)[0].Exclusive[0]; got != "/dev/gpu0" {
		t.Fatalf("list exposed internal device slice: %q", got)
	}

	other := testRequest()
	other.Pool, other.Runner, other.JobID = "pool-b", "runner-b", "job-b"
	other.Exclusive = []string{"/dev/gpu0", "/dev/gpu1"}
	expectBlocked(t, a, other)
	other.Pool, other.Runner = "pool-c", "runner-c"
	other.Exclusive = []string{"/dev/gpu1"}
	second := mustAcquire(t, a, other)
	mustRelease(t, first)
	other.Pool, other.Runner = "pool-b", "runner-b"
	other.Exclusive = []string{"/dev/gpu0"}
	third := mustAcquire(t, a, other)
	mustRelease(t, second)
	mustRelease(t, third)
}

func TestCapacityArithmeticDoesNotOverflow(t *testing.T) {
	a := testAllocator(t, testRoot(t))
	req := testRequest()
	req.Capacity = Budget{CPU: math.MaxInt64, Memory: math.MaxInt64}
	req.Reservation = Budget{CPU: math.MaxInt64 - 1, Memory: math.MaxInt64 - 1}
	first := mustAcquire(t, a, req)
	req.JobID = "second"
	req.Reservation = Budget{CPU: 2, Memory: 2}
	expectBlocked(t, a, req)
	req.Reservation = Budget{CPU: 1, Memory: 1}
	second := mustAcquire(t, a, req)
	expectBlocked(t, a, req)
	mustRelease(t, first)
	mustRelease(t, second)
}

func TestQuarantineRecoveryAndLeaseCopies(t *testing.T) {
	a := testAllocator(t, testRoot(t))
	req := testRequest()
	req.Concurrency = 1
	lease := mustAcquire(t, a, req)
	copyOfLease := *lease
	if err := a.Recover(context.Background(), lease.ID()); err == nil || !strings.Contains(err.Error(), "active") {
		t.Fatalf("recovered active lease: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := lease.Release(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled release: %v", err)
	}
	if records := mustList(t, a); len(records) != 1 || !records[0].Active {
		t.Fatalf("canceled release changed owner: %+v", records)
	}
	expectBlocked(t, a, req)
	if err := lease.Quarantine(); err != nil {
		t.Fatal(err)
	}
	if err := copyOfLease.Release(context.Background()); err == nil {
		t.Fatal("copied lease released a quarantined reservation")
	}
	if records := mustList(t, a); len(records) != 1 || records[0].Active {
		t.Fatalf("quarantine did not leave orphan: %+v", records)
	}
	expectBlocked(t, a, req)
	if err := a.Recover(ctx, lease.ID()); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled recovery: %v", err)
	}
	if err := a.Recover(context.Background(), "../not-a-lease"); err == nil {
		t.Fatal("accepted unsafe recovery ID")
	}
	if err := a.Recover(context.Background(), lease.ID()); err != nil {
		t.Fatalf("recover orphan: %v", err)
	}
	if err := a.Recover(context.Background(), lease.ID()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recover absent record: %v", err)
	}
	replacement := mustAcquire(t, a, req)
	mustRelease(t, replacement)
	if err := replacement.Release(context.Background()); err != nil {
		t.Fatalf("release is not idempotent: %v", err)
	}
}

func TestCanceledTransactionWaitDoesNotChangeLease(t *testing.T) {
	root := testRoot(t)
	a := testAllocator(t, root)
	req := testRequest()
	req.Concurrency = 1
	lease := mustAcquire(t, a, req)
	dir, err := openStateDir(root)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := dir.openLock(transactionName)
	if err != nil {
		t.Fatal(err)
	}
	locked, err := filelock.Try(lock)
	if err != nil || !locked {
		t.Fatalf("hold transaction lock: locked=%v err=%v", locked, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	started := time.Now()
	busyLease, ok, acquireErr := a.TryAcquire(ctx, req)
	cancel()
	if acquireErr != nil || ok || busyLease != nil || time.Since(started) > time.Second {
		t.Fatalf("try acquire blocked on transaction lock: lease=%v ok=%v err=%v", busyLease, ok, acquireErr)
	}
	for name, operation := range map[string]func(context.Context) error{
		"list":    func(ctx context.Context) error { _, err := a.List(ctx); return err },
		"recover": func(ctx context.Context) error { return a.Recover(ctx, lease.ID()) },
		"release": func(ctx context.Context) error { return lease.Release(ctx) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 35*time.Millisecond)
			defer cancel()
			if err := operation(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("lock wait ignored cancellation: %v", err)
			}
		})
	}
	if err := closeFile(lock, "test transaction lock"); err != nil {
		t.Fatal(err)
	}
	if err := dir.close(); err != nil {
		t.Fatal(err)
	}
	if records := mustList(t, a); len(records) != 1 || !records[0].Active {
		t.Fatalf("canceled transaction altered lease: %+v", records)
	}
	expectBlocked(t, a, req)
	mustRelease(t, lease)
}

func TestReleaseWaitForLeaseIsCancellable(t *testing.T) {
	a := testAllocator(t, testRoot(t))
	lease := mustAcquire(t, a, testRequest())
	<-lease.handle.gate
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Millisecond)
	err := lease.Release(ctx)
	cancel()
	lease.handle.gate <- struct{}{}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lease gate ignored cancellation: %v", err)
	}
	mustRelease(t, lease)
}

func TestConcurrentAdmissionIsAtomic(t *testing.T) {
	a := testAllocator(t, testRoot(t))
	const workers, slots = 32, 4
	start := make(chan struct{})
	type result struct {
		lease *Lease
		ok    bool
		err   error
	}
	results := make(chan result, workers)
	var wait sync.WaitGroup
	var admitted atomic.Int64
	for i := 0; i < workers; i++ {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			<-start
			req := testRequest()
			req.Concurrency = workers
			req.Capacity = Budget{CPU: slots, Memory: slots}
			req.Reservation = Budget{CPU: 1, Memory: 1}
			req.JobID = fmt.Sprintf("job-%d", i)
			deadline := time.Now().Add(10 * time.Second)
			for {
				lease, ok, err := a.TryAcquire(context.Background(), req)
				if err != nil || ok {
					if ok {
						admitted.Add(1)
					}
					results <- result{lease, ok, err}
					return
				}
				if admitted.Load() >= slots {
					results <- result{}
					return
				}
				if time.Now().After(deadline) {
					results <- result{err: errors.New("timed out retrying transaction contention")}
					return
				}
				time.Sleep(time.Millisecond)
			}
		}(i)
	}
	close(start)
	wait.Wait()
	close(results)
	var leases []*Lease
	for result := range results {
		if result.err != nil {
			t.Errorf("parallel acquisition: %v", result.err)
		} else if result.ok {
			leases = append(leases, result.lease)
		} else if result.lease != nil {
			t.Error("contention returned a lease")
		}
	}
	if len(leases) != slots {
		for _, lease := range leases {
			if err := lease.Quarantine(); err != nil {
				t.Errorf("quarantine: %v", err)
			}
		}
		t.Fatalf("admitted %d, want %d", len(leases), slots)
	}
	if records := mustList(t, a); len(records) != slots {
		t.Fatalf("ledger has %d records, want %d", len(records), slots)
	}
	errorsCh := make(chan error, slots)
	for _, lease := range leases {
		wait.Add(1)
		go func(lease *Lease) {
			defer wait.Done()
			errorsCh <- lease.Release(context.Background())
		}(lease)
	}
	wait.Wait()
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Errorf("parallel release: %v", err)
		}
	}
	if records := mustList(t, a); len(records) != 0 {
		t.Fatalf("parallel release left %d records", len(records))
	}
}

func TestReleaseRejectsChangedRoot(t *testing.T) {
	root := testRoot(t)
	a := testAllocator(t, root)
	lease := mustAcquire(t, a, testRequest())
	moved := root + "-moved"
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(context.Background()); err == nil || !strings.Contains(err.Error(), "root changed") {
		t.Fatalf("release accepted a replacement root: %v", err)
	}
	if records := mustList(t, testAllocator(t, moved)); len(records) != 1 || !records[0].Active {
		t.Fatalf("original lease was altered: %+v", records)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(moved, root); err != nil {
		t.Fatal(err)
	}
	mustRelease(t, lease)
}

func TestCorruptLedgerDoesNotReleaseLiveLease(t *testing.T) {
	root := testRoot(t)
	a := testAllocator(t, root)
	lease := mustAcquire(t, a, testRequest())
	path := filepath.Join(root, ledgerName)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(context.Background()); err == nil {
		t.Fatal("released through corrupt ledger")
	}
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	if records := mustList(t, a); len(records) != 1 || !records[0].Active {
		t.Fatalf("failed release closed owner: %+v", records)
	}
	mustRelease(t, lease)
}

func TestUnsupportedPlatformsFailClosed(t *testing.T) {
	if filesystemSupported {
		t.Skip("platform has a durable filesystem implementation")
	}
	root, err := filepath.Abs("runnerpool-unsupported-test")
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.List(context.Background()); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("unsupported platform error: %v", err)
	}
}
