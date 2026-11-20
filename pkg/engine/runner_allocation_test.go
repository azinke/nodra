package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

type testRunnerAllocator struct {
	mu         sync.Mutex
	blocked    map[string]bool
	leases     []*testRunnerLease
	releaseErr error
}

func (allocator *testRunnerAllocator) TryAcquire(_ context.Context, runner string, _ JobIdentity) (RunnerLease, bool, error) {
	allocator.mu.Lock()
	defer allocator.mu.Unlock()
	if allocator.blocked[runner] {
		return nil, false, nil
	}
	lease := &testRunnerLease{releaseErr: allocator.releaseErr}
	allocator.leases = append(allocator.leases, lease)
	return lease, true, nil
}

type testRunnerLease struct {
	released    bool
	quarantined bool
	releaseErr  error
}

func (lease *testRunnerLease) ID() string { return "test-lease" }
func (lease *testRunnerLease) Release(context.Context) error {
	lease.released = true
	return lease.releaseErr
}
func (lease *testRunnerLease) Quarantine() error {
	lease.quarantined = true
	return nil
}

func TestRunnerAllocationSpillsPastBusyPool(t *testing.T) {
	allocator := &testRunnerAllocator{blocked: map[string]bool{"a": true}}
	profile := RunnerProfile{Backend: "fake", RunUntagged: true, Concurrency: 1}
	runner := extensionEngine(t, &fakeBackend{}, Options{
		RunnerAllocator: allocator, Runners: map[string]RunnerProfile{"a": profile, "b": profile},
	}).(*engine)
	root := &rootExecution{slots: make(chan struct{}, 1)}
	name, release, err := runner.acquireRunner(context.Background(), []string{"a", "b"}, JobIdentity{}, root)
	if err != nil || name != "b" {
		t.Fatalf("available candidate not selected: %q %v", name, err)
	}
	if err := release(false); err != nil {
		t.Fatal(err)
	}
	if len(root.slots) != 0 || !allocator.leases[0].released {
		t.Fatal("runner or root capacity was not released")
	}
}

func TestRunnerAllocationWaitsForExternalRelease(t *testing.T) {
	allocator := &testRunnerAllocator{blocked: map[string]bool{"runner": true}}
	profile := RunnerProfile{Backend: "fake", Concurrency: 1, QueueLimit: 1, QueueTimeout: time.Second}
	runner := extensionEngine(t, &fakeBackend{}, Options{
		RunnerAllocator: allocator, Runners: map[string]RunnerProfile{"runner": profile},
	}).(*engine)
	root := &rootExecution{slots: make(chan struct{}, 1)}
	done := make(chan error, 1)
	go func() {
		_, release, err := runner.acquireRunner(context.Background(), []string{"runner"}, JobIdentity{}, root)
		if err == nil {
			err = release(false)
		}
		done <- err
	}()
	deadline := time.After(time.Second)
	for {
		runner.runnerMu.Lock()
		waiting := runner.runners["runner"].waiting
		runner.runnerMu.Unlock()
		if waiting > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("runner did not enter its bounded queue")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	if len(root.slots) != 0 {
		t.Fatal("root capacity was held while waiting for the pool")
	}
	allocator.mu.Lock()
	allocator.blocked["runner"] = false
	allocator.mu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("external release was not observed")
	}
}

func TestRunnerAllocationQuarantinedWhenCleanupFails(t *testing.T) {
	allocator := &testRunnerAllocator{}
	backend := extensionBackend{execute: func(context.Context, JobInvocation, JobOutput) (JobResult, error) {
		return JobResult{}, fmt.Errorf("container removal: %w", ErrWorkspaceBusy)
	}}
	profile := RunnerProfile{Backend: "fake", RunUntagged: true, Concurrency: 1}
	runner := extensionEngine(t, backend, Options{
		RunnerAllocator: allocator, Runners: map[string]RunnerProfile{"runner": profile},
	})
	resolved := plan(t, runner, newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Path: "run"}}))
	_, err := runner.Run(context.Background(), resolved, RunOptions{})
	if err == nil || !errors.Is(err, ErrWorkspaceBusy) {
		t.Fatalf("cleanup failure not surfaced: %v", err)
	}
	if len(allocator.leases) != 1 || !allocator.leases[0].quarantined || allocator.leases[0].released {
		t.Fatalf("failed cleanup did not retain the reservation: %#v", allocator.leases)
	}
}

func TestTimedOutRunnerRetainsLeaseWhenCleanupFails(t *testing.T) {
	allocator := &testRunnerAllocator{}
	backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
		<-ctx.Done()
		return JobResult{}, errors.Join(ctx.Err(), ErrWorkspaceBusy)
	}}
	runner := extensionEngine(t, backend, Options{
		RunnerAllocator: allocator,
		Runners:         map[string]RunnerProfile{"runner": {Backend: "fake", RunUntagged: true, Concurrency: 1}},
	})
	resolved := plan(t, runner, newWorkflow(t, workflow.Job{
		ID: "job", Action: workflow.Command{Path: "run", Timeout: 20 * time.Millisecond},
	}))
	_, err := runner.Run(context.Background(), resolved, RunOptions{})
	if !errors.Is(err, ErrWorkspaceBusy) {
		t.Fatalf("timeout hid cleanup failure: %v", err)
	}
	if len(allocator.leases) != 1 || !allocator.leases[0].quarantined || allocator.leases[0].released {
		t.Fatalf("timeout released a busy workspace lease: %#v", allocator.leases)
	}
}

type failingWorkspaceProvider struct{}

func (failingWorkspaceProvider) Prepare(context.Context, JobIdentity) (Workspace, error) {
	return nil, errors.New("workspace preparation failed")
}
func (failingWorkspaceProvider) Finish(context.Context, string) error { return nil }

func TestPreExecutionFailureReleasesRunnerLease(t *testing.T) {
	allocator := &testRunnerAllocator{}
	backend := extensionBackend{execute: func(context.Context, JobInvocation, JobOutput) (JobResult, error) {
		t.Error("backend ran after workspace preparation failed")
		return JobResult{}, nil
	}}
	runner := extensionEngine(t, backend, Options{
		Workspaces: failingWorkspaceProvider{}, RunnerAllocator: allocator,
		Runners: map[string]RunnerProfile{"runner": {Backend: "fake", RunUntagged: true, Concurrency: 1}},
	})
	resolved := plan(t, runner, newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Path: "run"}}))
	if _, err := runner.Run(context.Background(), resolved, RunOptions{}); err == nil {
		t.Fatal("workspace preparation failure was hidden")
	}
	if len(allocator.leases) != 1 || !allocator.leases[0].released || allocator.leases[0].quarantined {
		t.Fatalf("pre-execution failure retained lease: %#v", allocator.leases)
	}
}

func TestSuccessfulRunnerReportsLeaseReleaseTimeout(t *testing.T) {
	allocator := &testRunnerAllocator{releaseErr: context.DeadlineExceeded}
	backend := extensionBackend{execute: func(context.Context, JobInvocation, JobOutput) (JobResult, error) {
		return JobResult{}, nil
	}}
	runner := extensionEngine(t, backend, Options{
		RunnerAllocator: allocator,
		Runners:         map[string]RunnerProfile{"runner": {Backend: "fake", RunUntagged: true, Concurrency: 1}},
	})
	resolved := plan(t, runner, newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Path: "run"}}))
	result, err := runner.Run(context.Background(), resolved, RunOptions{})
	if err == nil || !strings.Contains(err.Error(), "runner allocation cleanup failed") || result.Outcome != OutcomeFailed {
		t.Fatalf("release timeout was mistaken for cancellation: %#v %v", result, err)
	}
	if len(allocator.leases) != 1 || !allocator.leases[0].quarantined {
		t.Fatal("failed release did not quarantine the lease")
	}
}

func TestCanceledRunnerReportsLeaseReleaseFailure(t *testing.T) {
	allocator := &testRunnerAllocator{releaseErr: errors.New("test release failure")}
	started := make(chan struct{})
	backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
		close(started)
		<-ctx.Done()
		return JobResult{}, ctx.Err()
	}}
	runner := extensionEngine(t, backend, Options{
		RunnerAllocator: allocator,
		Runners:         map[string]RunnerProfile{"runner": {Backend: "fake", RunUntagged: true, Concurrency: 1}},
	})
	resolved := plan(t, runner, newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Path: "run"}}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan RunResult, 1)
	go func() {
		result, _ := runner.Run(ctx, resolved, RunOptions{})
		done <- result
	}()
	<-started
	cancel()
	result := <-done
	for _, diagnostic := range result.Diagnostics {
		if strings.Contains(diagnostic.Message, "test release failure") {
			if len(allocator.leases) != 1 || !allocator.leases[0].quarantined {
				t.Fatal("failed release did not quarantine the lease")
			}
			return
		}
	}
	t.Fatalf("release failure was hidden by cancellation: %#v", result.Diagnostics)
}
