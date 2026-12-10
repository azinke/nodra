package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

type externalCoordinationTest struct {
	mu             sync.Mutex
	held           map[string]bool
	failure        error
	releaseFailure error
	registered     []SupersessionContext
	acquire        func(context.Context) error
}

func (external *externalCoordinationTest) TryAcquireResource(ctx context.Context, scope, group string) (ExternalResourceLease, bool, error) {
	if external.acquire != nil {
		if err := external.acquire(ctx); err != nil {
			return nil, false, err
		}
	}
	external.mu.Lock()
	defer external.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if external.failure != nil {
		return nil, false, external.failure
	}
	key := scope + ":" + group
	if external.held[key] {
		return nil, false, nil
	}
	external.held[key] = true
	return externalCoordinationLease{external, key}, true, nil
}

func (external *externalCoordinationTest) RegisterRun(_ context.Context, _ string, supersession SupersessionContext, _ workflow.AutoCancelPolicy, _ func(), _ func(error)) (func() error, error) {
	external.mu.Lock()
	external.registered = append(external.registered, supersession)
	external.mu.Unlock()
	return func() error { return nil }, nil
}

func TestSuppressSupersessionIncludesMappedProjectChildren(t *testing.T) {
	external := &externalCoordinationTest{held: make(map[string]bool)}
	child := newWorkflow(t, workflow.Job{ID: "child", Action: workflow.Command{Path: "run"}})
	runner := extensionEngine(t, extensionBackend{execute: func(context.Context, JobInvocation, JobOutput) (JobResult, error) {
		return JobResult{}, nil
	}}, Options{ChildWorkspaces: map[string]ChildWorkspace{"project": {
		Workspaces: newFakeWorkspaces(t), CoordinationScope: "mapped",
		Supersession: SupersessionContext{Ref: "main", Commit: "child-commit", NewCommit: true},
	}}})
	graph := newWorkflow(t, workflow.Job{ID: "bridge", Trigger: &workflow.Trigger{
		Workflow: &child, Workspace: "project", Strategy: "mirror",
	}})
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{
		Coordinator: NewCoordinatorWithExternal(external), CoordinationScope: "root",
		Supersession:         SupersessionContext{Ref: "main", Commit: "root-commit", NewCommit: true},
		SuppressSupersession: true,
	})
	if err != nil || result.Outcome != OutcomeSuccess {
		t.Fatalf("run: %#v %v", result, err)
	}
	if len(external.registered) != 2 {
		t.Fatalf("root/child registrations: %#v", external.registered)
	}
	for _, supersession := range external.registered {
		if supersession.NewCommit {
			t.Fatalf("suppression lost in run tree: %#v", external.registered)
		}
	}
}

type externalCoordinationLease struct {
	external *externalCoordinationTest
	key      string
}

func (lease externalCoordinationLease) Release() error {
	lease.external.mu.Lock()
	defer lease.external.mu.Unlock()
	delete(lease.external.held, lease.key)
	return lease.external.releaseFailure
}

func TestExternalCoordinationErrorsReachEngine(t *testing.T) {
	for _, release := range []bool{false, true} {
		t.Run(fmt.Sprintf("release=%v", release), func(t *testing.T) {
			want := errors.New("coordination storage failed")
			external := &externalCoordinationTest{held: make(map[string]bool)}
			if release {
				external.releaseFailure = want
			} else {
				external.failure = want
			}
			runner := newTestEngine(t, &fakeBackend{})
			graph := newWorkflow(t, workflow.Job{ID: "job", ResourceGroup: "deploy", Action: workflow.Command{Path: "run"}})
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			result, err := runner.Run(ctx, plan(t, runner, graph), RunOptions{
				Coordinator: NewCoordinatorWithExternal(external), CoordinationScope: "project",
			})
			if !errors.Is(err, want) || result.Outcome != OutcomeFailed {
				t.Fatalf("coordination error was lost: %#v %v", result, err)
			}
		})
	}
}

func TestExternalResourceAcquisitionUsesRunCancellation(t *testing.T) {
	started, unblock := make(chan struct{}), make(chan struct{})
	defer close(unblock)
	external := &externalCoordinationTest{held: make(map[string]bool), acquire: func(ctx context.Context) error {
		close(started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-unblock:
			return errors.New("test acquisition unblocked")
		}
	}}
	runner := newTestEngine(t, &fakeBackend{})
	graph := newWorkflow(t, workflow.Job{ID: "job", ResourceGroup: "deploy", Action: workflow.Command{Path: "run"}})
	planned := plan(t, runner, graph)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan RunResult, 1)
	go func() {
		result, err := runner.Run(ctx, planned, RunOptions{
			Coordinator: NewCoordinatorWithExternal(external), CoordinationScope: "project",
		})
		if err != nil {
			result.Outcome = OutcomeFailed
		}
		done <- result
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("resource acquisition did not start")
	}
	cancel()
	select {
	case result := <-done:
		if result.Outcome != OutcomeCanceled {
			t.Fatalf("acquisition cancellation became infrastructure failure: %#v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("resource acquisition ignored run cancellation")
	}
}

func TestExternalCoordinatorWaitingDoesNotConsumeCapacity(t *testing.T) {
	external := &externalCoordinationTest{held: map[string]bool{"project:busy": true}}
	coordinator := NewCoordinatorWithExternal(external)
	counter := &slotCounter{limit: 1, coordinator: coordinator}
	ctx, cancel := context.WithCancel(context.Background())
	var waitingSlot *slotReservation
	busy := make(chan *ResourceLease, 1)
	id := coordinator.enqueueResourceContext(ctx, "project", "busy", func() bool {
		waitingSlot = counter.reserve()
		return waitingSlot != nil
	}, func(lease *ResourceLease) { busy <- lease }, func(err error) { t.Error(err) })
	if counter.count() != 0 {
		t.Fatal("external resource waiter consumed execution capacity")
	}
	var freeSlot *slotReservation
	free := make(chan *ResourceLease, 1)
	coordinator.enqueueResourceContext(context.Background(), "project", "free", func() bool {
		freeSlot = counter.reserve()
		return freeSlot != nil
	}, func(lease *ResourceLease) { free <- lease }, func(err error) { t.Error(err) })
	select {
	case lease := <-free:
		cancel()
		coordinator.cancelResourceWaiter(id)
		freeSlot.release()
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("busy group blocked unrelated group")
	}
	external.mu.Lock()
	delete(external.held, "project:busy")
	external.mu.Unlock()
	coordinator.NotifyCapacity()
	select {
	case <-busy:
		t.Fatal("canceled external waiter was granted")
	default:
	}
	if counter.count() != 0 {
		t.Fatal("canceled waiter retained capacity")
	}
}

func TestPendingResourceGroupDoesNotBlockAnotherRunWithoutCapacity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	external := &externalCoordinationTest{held: make(map[string]bool)}
	firstCoordinator := NewCoordinatorWithExternal(external)
	secondCoordinator := NewCoordinatorWithExternal(external)
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstBackend := extensionBackend{execute: func(ctx context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
		if invocation.Job.ID == "a-busy" {
			close(firstStarted)
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return JobResult{}, ctx.Err()
			}
		}
		return JobResult{}, nil
	}}
	first := newTestEngine(t, firstBackend)
	firstPlan := plan(t, first, newWorkflow(t,
		workflow.Job{ID: "a-busy", Action: workflow.Command{Path: "run"}},
		workflow.Job{ID: "b-waiting", ResourceGroup: "deploy", Action: workflow.Command{Path: "run"}},
	))
	type runResult struct {
		result RunResult
		err    error
	}
	firstDone := make(chan runResult, 1)
	go func() {
		result, err := first.Run(ctx, firstPlan, RunOptions{
			Concurrency: 1, Coordinator: firstCoordinator, CoordinationScope: "project",
		})
		firstDone <- runResult{result, err}
	}()
	select {
	case <-firstStarted:
	case <-ctx.Done():
		t.Fatal("first job did not start")
	}
	for {
		firstCoordinator.mu.Lock()
		state := firstCoordinator.resources["project\x00deploy"]
		held, queued := state != nil && state.held, state != nil && len(state.waiters) > 0
		firstCoordinator.mu.Unlock()
		if held {
			t.Fatal("pending job acquired the resource group without run capacity")
		}
		if queued {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("resource-group waiter was not queued")
		case <-time.After(time.Millisecond):
		}
	}

	secondStarted := make(chan struct{})
	second := newTestEngine(t, extensionBackend{execute: func(context.Context, JobInvocation, JobOutput) (JobResult, error) {
		close(secondStarted)
		return JobResult{}, nil
	}})
	secondPlan := plan(t, second, newWorkflow(t, workflow.Job{
		ID: "other-run", ResourceGroup: "deploy", Action: workflow.Command{Path: "run"},
	}))
	secondDone := make(chan runResult, 1)
	go func() {
		result, err := second.Run(ctx, secondPlan, RunOptions{
			Concurrency: 1, Coordinator: secondCoordinator, CoordinationScope: "project",
		})
		secondDone <- runResult{result, err}
	}()
	select {
	case <-secondStarted:
	case <-ctx.Done():
		t.Fatal("pending job blocked another run's resource group")
	}
	select {
	case run := <-secondDone:
		if run.err != nil || run.result.Outcome != OutcomeSuccess {
			t.Fatalf("second run: %#v %v", run.result, run.err)
		}
	case <-ctx.Done():
		t.Fatal("second run did not finish")
	}
	close(releaseFirst)
	select {
	case run := <-firstDone:
		if run.err != nil || run.result.Outcome != OutcomeSuccess {
			t.Fatalf("first run: %#v %v", run.result, run.err)
		}
	case <-ctx.Done():
		t.Fatal("first run did not finish")
	}
}

func TestExternalCoordinatorRetriesAfterAnotherInstanceReleases(t *testing.T) {
	external := &externalCoordinationTest{held: make(map[string]bool)}
	first, second := NewCoordinatorWithExternal(external), NewCoordinatorWithExternal(external)
	one, two := make(chan *ResourceLease, 1), make(chan *ResourceLease, 1)
	first.enqueueResource("project", "deploy", func() bool { return true }, func(lease *ResourceLease) { one <- lease })
	second.enqueueResource("project", "deploy", func() bool { return true }, func(lease *ResourceLease) { two <- lease })
	select {
	case <-two:
		t.Fatal("separate coordinator bypassed external resource group")
	default:
	}
	if err := (<-one).Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case lease := <-two:
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("external waiter was not retried")
	}
}

func TestExternalCoordinatorReportsAcquisitionFailureWithoutReservation(t *testing.T) {
	problem := errors.New("unsafe coordination state")
	coordinator := NewCoordinatorWithExternal(&externalCoordinationTest{failure: problem})
	reserved := false
	var reported error
	coordinator.enqueueResourceContext(context.Background(), "project", "deploy",
		func() bool { reserved = true; return true },
		func(*ResourceLease) { t.Fatal("failed resource was granted") },
		func(err error) { reported = err })
	if reserved || !errors.Is(reported, problem) {
		t.Fatalf("reserved=%v reported=%v", reserved, reported)
	}
}

func TestExternalCoordinatorWithoutCapacityReleasesExternalReservation(t *testing.T) {
	external := &externalCoordinationTest{held: make(map[string]bool)}
	coordinator := NewCoordinatorWithExternal(external)
	counter := &slotCounter{limit: 1, coordinator: coordinator}
	occupied := counter.reserve()
	granted := make(chan *ResourceLease, 1)
	var slot *slotReservation
	coordinator.enqueueResource("project", "deploy", func() bool {
		slot = counter.reserve()
		return slot != nil
	}, func(lease *ResourceLease) { granted <- lease })
	external.mu.Lock()
	held := external.held["project:deploy"]
	external.mu.Unlock()
	if held {
		t.Fatal("resource held without execution capacity")
	}
	occupied.release()
	select {
	case lease := <-granted:
		slot.release()
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("returned capacity did not grant external group")
	}
}
