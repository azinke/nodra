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

func (e *engine) acquireRunner(ctx context.Context, candidates []string, identity JobIdentity, root *rootExecution) (string, func(bool) error, error) {
	return e.acquireRunnerWithSlot(ctx, candidates, identity, root, nil, nil)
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

func TestRunnerWaitStaysPendingAndDoesNotBlockOtherRunners(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := make(chan string, 3)
	release := make(chan struct{})
	backend := extensionBackend{execute: func(ctx context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
		started <- invocation.Job.ID
		if invocation.Job.ID == "a-running" {
			select {
			case <-release:
			case <-ctx.Done():
				return JobResult{}, ctx.Err()
			}
		}
		return JobResult{}, nil
	}}
	events := make(channelEventSink, 32)
	runner := extensionEngine(t, backend, Options{
		Events: events,
		Runners: map[string]RunnerProfile{
			"slow": {Backend: "fake", Tags: []string{"slow"}, Concurrency: 1},
			"fast": {Backend: "fake", Tags: []string{"fast"}, Concurrency: 1},
		},
	})
	graph := newWorkflow(t,
		workflow.Job{ID: "a-running", Tags: []string{"slow"}, Action: workflow.Command{Path: "run"}},
		workflow.Job{ID: "a-waiting", Tags: []string{"slow"}, ResourceGroup: "deploy", Action: workflow.Command{Path: "run", Timeout: 75 * time.Millisecond}},
		workflow.Job{ID: "b-free", Tags: []string{"fast"}, Action: workflow.Command{Path: "run"}},
	)
	planned := plan(t, runner, graph)
	done := make(chan RunResult, 1)
	go func() {
		result, err := runner.Run(ctx, planned, RunOptions{Concurrency: 2})
		if err != nil {
			t.Error(err)
		}
		done <- result
	}()
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case id := <-started:
			if id == "a-waiting" {
				t.Fatal("job started before its runner was free")
			}
			seen[id] = true
		case <-ctx.Done():
			t.Fatal("available runner was blocked by waiting job")
		}
	}
	select {
	case id := <-started:
		t.Fatalf("unexpected start while runner busy: %s", id)
	case <-time.After(150 * time.Millisecond):
	}
	for len(events) > 0 {
		event := <-events
		if event.Type == EventJobStarted && event.JobID == "a-waiting" {
			t.Fatal("waiting job was reported as running")
		}
	}
	close(release)
	select {
	case result := <-done:
		if result.Outcome != OutcomeSuccess {
			t.Fatalf("runner wait consumed job timeout: %#v", result)
		}
	case <-ctx.Done():
		t.Fatal("run did not complete after runner was released")
	}
}

func TestCanceledRunnerWaitHasNoAttempt(t *testing.T) {
	started := make(chan struct{})
	backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
		close(started)
		<-ctx.Done()
		return JobResult{}, ctx.Err()
	}}
	runner := extensionEngine(t, backend, Options{
		Runners: map[string]RunnerProfile{"runner": {Backend: "fake", RunUntagged: true, Concurrency: 1}},
	})
	graph := newWorkflow(t,
		workflow.Job{ID: "a-running", Action: workflow.Command{Path: "run"}},
		workflow.Job{ID: "b-waiting", ResourceGroup: "deploy", Action: workflow.Command{Path: "run"}},
	)
	planned := plan(t, runner, graph)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	coordinator := NewCoordinator()
	done := make(chan RunResult, 1)
	go func() {
		result, _ := runner.Run(ctx, planned, RunOptions{
			Concurrency: 2, Coordinator: coordinator, CoordinationScope: "project",
		})
		done <- result
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first job did not start")
	}
	for {
		coordinator.mu.Lock()
		state := coordinator.resources["project\x00deploy"]
		held := state != nil && state.held
		coordinator.mu.Unlock()
		if held {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("waiting job did not acquire its resource group")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case result := <-done:
		if result.Outcome != OutcomeCanceled || result.Jobs[1].Status != StatusCanceled || len(result.Jobs[1].Attempts) != 0 {
			t.Fatalf("canceled waiting job: %#v", result)
		}
		coordinator.mu.Lock()
		state := coordinator.resources["project\x00deploy"]
		held := state != nil && state.held
		coordinator.mu.Unlock()
		if held {
			t.Fatal("canceled waiting job retained its resource group")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled admission did not finish")
	}
}

func TestRunnerQueueTimeoutFailsWithoutStartingAttempt(t *testing.T) {
	started := make(chan struct{})
	backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
		close(started)
		<-ctx.Done()
		return JobResult{}, ctx.Err()
	}}
	runner := extensionEngine(t, backend, Options{
		Runners: map[string]RunnerProfile{"runner": {
			Backend: "fake", RunUntagged: true, Concurrency: 1, QueueLimit: 1, QueueTimeout: 75 * time.Millisecond,
		}},
	})
	graph := newWorkflow(t,
		workflow.Job{ID: "a-running", Action: workflow.Command{Path: "run"}},
		workflow.Job{ID: "b-waiting", Action: workflow.Command{Path: "run"}},
	)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result, err := runner.Run(ctx, plan(t, runner, graph), RunOptions{Concurrency: 2})
	if err == nil || !strings.Contains(err.Error(), "runner queue wait timed out") ||
		result.Jobs[1].Status != StatusFailed || len(result.Jobs[1].Attempts) != 0 {
		t.Fatalf("queued job timeout: %#v %v", result, err)
	}
	select {
	case <-started:
	default:
		t.Fatal("first job did not start")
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
