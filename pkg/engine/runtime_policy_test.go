package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

type resultBackend struct {
	run func(context.Context, JobInvocation) (JobResult, error)
}

type channelEventSink chan Event

func (sink channelEventSink) Emit(_ context.Context, event Event) error {
	sink <- event
	return nil
}

func (backend resultBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (backend resultBackend) Execute(ctx context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
	return backend.run(ctx, invocation)
}

type supersessionBackend struct {
	started  chan string
	release  chan struct{}
	canceled chan string
}

func (backend *supersessionBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (backend *supersessionBackend) Execute(ctx context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
	if invocation.Job.ID == "new" {
		return JobResult{}, nil
	}
	backend.started <- invocation.Job.ID
	select {
	case <-ctx.Done():
		backend.canceled <- invocation.Job.ID
		return JobResult{}, ctx.Err()
	case <-backend.release:
		return JobResult{}, nil
	}
}

func TestExitCodeAllowFailureUsesFinalAttemptAndPublishesOutcome(t *testing.T) {
	sink := &recordingSink{}
	backend := resultBackend{run: func(_ context.Context, invocation JobInvocation) (JobResult, error) {
		if invocation.Job.ID != "build" {
			return JobResult{}, nil
		}
		if invocation.Attempt == 1 {
			return JobResult{ExitCode: 17}, nil
		}
		return JobResult{}, nil
	}}
	runner := newTestEngine(t, backend, Options{Events: sink})
	graph := newWorkflow(t,
		workflow.Job{
			ID: "build", Action: workflow.Command{Path: "build"}, Retries: 1,
			RetryPolicy:           &workflow.RetryPolicy{ExitCodes: []int{17}},
			AllowFailureExitCodes: []int{17},
		},
		workflow.Job{ID: "success", Action: workflow.Command{Path: "success"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}}},
		workflow.Job{ID: "failure", Action: workflow.Command{Path: "failure"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnFailure}}},
	)
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{Concurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != OutcomeSuccess || len(result.Jobs[0].Attempts) != 2 ||
		result.Jobs[0].AllowedFailure || result.Jobs[0].Status != StatusSuccess {
		t.Fatalf("final retry result = %#v", result)
	}
	statuses := map[string]JobStatus{}
	for _, job := range result.Jobs {
		statuses[job.JobID] = job.Status
	}
	if statuses["success"] != StatusSuccess || statuses["failure"] != StatusSkipped {
		t.Fatalf("dependency statuses = %#v", statuses)
	}
}

func TestAllowedExitCodeAffectsOnlyFinalFailureAndDependencyTruth(t *testing.T) {
	sink := &recordingSink{}
	backend := resultBackend{run: func(_ context.Context, invocation JobInvocation) (JobResult, error) {
		if invocation.Job.ID != "build" {
			return JobResult{}, nil
		}
		return JobResult{ExitCode: 17}, nil
	}}
	runner := newTestEngine(t, backend, Options{Events: sink})
	graph := newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}, AllowFailureExitCodes: []int{17}},
		workflow.Job{ID: "success", Action: workflow.Command{Path: "success"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}}},
		workflow.Job{ID: "failure", Action: workflow.Command{Path: "failure"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnFailure}}},
	)
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{Concurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != OutcomeSuccess || result.Jobs[0].Status != StatusFailed ||
		!result.Jobs[0].AllowedFailure || len(result.Jobs[0].Attempts) != 1 ||
		result.Jobs[0].Attempts[0].ExitCode != 17 || result.Jobs[0].Attempts[0].FailureKind != workflow.FailureScript {
		t.Fatalf("allowed exit result = %#v", result)
	}
	statuses := map[string]JobStatus{}
	for _, job := range result.Jobs {
		statuses[job.JobID] = job.Status
	}
	if statuses["success"] != StatusSuccess || statuses["failure"] != StatusSkipped {
		t.Fatalf("dependency statuses = %#v", statuses)
	}
	var finished *Event
	for index := range sink.events {
		if sink.events[index].Type == EventJobFinished && sink.events[index].JobID == "build" {
			finished = &sink.events[index]
		}
	}
	if finished == nil || !finished.AllowedFailure || finished.ExitCode != 17 || finished.FailureKind != workflow.FailureScript {
		t.Fatalf("allowed-failure event = %#v", finished)
	}
}

func TestRetryPolicyMatchesFailureKindOrExitCode(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	backend := resultBackend{run: func(context.Context, JobInvocation) (JobResult, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		if attempts == 1 {
			return JobResult{ExitCode: 23, FailureKind: workflow.FailureScript}, nil
		}
		return JobResult{}, nil
	}}
	runner := newTestEngine(t, backend)
	graph := newWorkflow(t, workflow.Job{
		ID: "build", Action: workflow.Command{Path: "build"}, Retries: 1,
		RetryPolicy: &workflow.RetryPolicy{
			When:      []workflow.FailureKind{workflow.FailureJobTimeout},
			ExitCodes: []int{23},
		},
	})
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
	if err != nil || len(result.Jobs[0].Attempts) != 2 || result.Outcome != OutcomeSuccess {
		t.Fatalf("retry result = %#v, %v", result, err)
	}
}

func TestRunnerSystemFailureRetryDoesNotRetryScriptFailure(t *testing.T) {
	backend := resultBackend{run: func(context.Context, JobInvocation) (JobResult, error) {
		return JobResult{ExitCode: 1}, nil
	}}
	runner := newTestEngine(t, backend)
	graph := newWorkflow(t, workflow.Job{
		ID: "build", Action: workflow.Command{Path: "build"}, Retries: 1,
		RetryPolicy: &workflow.RetryPolicy{When: []workflow.FailureKind{workflow.FailureRunnerSystem}},
	})
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
	if err != nil || result.Outcome != OutcomeFailed || len(result.Jobs[0].Attempts) != 1 ||
		result.Jobs[0].Attempts[0].FailureKind != workflow.FailureScript {
		t.Fatalf("script failure result = %#v, %v", result, err)
	}
}

func TestRetryPolicyClassifiesTimeoutWithoutMagicExitInference(t *testing.T) {
	backend := resultBackend{run: func(_ context.Context, invocation JobInvocation) (JobResult, error) {
		if invocation.Attempt == 1 {
			return JobResult{ExitCode: 124}, nil
		}
		return JobResult{}, nil
	}}
	runner := newTestEngine(t, backend)
	graph := newWorkflow(t, workflow.Job{
		ID: "build", Action: workflow.Command{Path: "build"}, Retries: 1,
		RetryPolicy: &workflow.RetryPolicy{When: []workflow.FailureKind{workflow.FailureJobTimeout}},
	})
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
	if err != nil || len(result.Jobs[0].Attempts) != 1 || result.Outcome != OutcomeFailed ||
		result.Jobs[0].Attempts[0].FailureKind != workflow.FailureScript {
		t.Fatalf("exit 124 classification = %#v, %v", result, err)
	}
}

func TestCancellationCannotMatchAllowedExitCodeOrRetry(t *testing.T) {
	started := make(chan struct{})
	backend := resultBackend{run: func(ctx context.Context, _ JobInvocation) (JobResult, error) {
		close(started)
		<-ctx.Done()
		return JobResult{ExitCode: 124}, ctx.Err()
	}}
	runner := newTestEngine(t, backend)
	graph := newWorkflow(t, workflow.Job{
		ID: "build", Action: workflow.Command{Path: "build"}, Retries: 2,
		AllowFailureExitCodes: []int{124},
		RetryPolicy:           &workflow.RetryPolicy{ExitCodes: []int{124}},
	})
	executionPlan := plan(t, runner, graph)
	ctx, cancel := context.WithCancel(context.Background())
	resultCh := make(chan RunResult, 1)
	errCh := make(chan error, 1)
	go func() {
		result, err := runner.Run(ctx, executionPlan, RunOptions{})
		resultCh <- result
		errCh <- err
	}()
	<-started
	cancel()
	result := <-resultCh
	err := <-errCh
	if err != nil || result.Outcome != OutcomeCanceled || result.Jobs[0].Status != StatusCanceled ||
		result.Jobs[0].AllowedFailure || len(result.Jobs[0].Attempts) != 1 ||
		result.Jobs[0].Attempts[0].FailureKind != workflow.FailureCanceled {
		t.Fatalf("canceled result = %#v, %v", result, err)
	}
}

func TestAutoCancelOnFailurePreservesFailedRunOutcome(t *testing.T) {
	backend := resultBackend{run: func(_ context.Context, invocation JobInvocation) (JobResult, error) {
		if invocation.Job.ID == "failure" {
			return JobResult{ExitCode: 1}, nil
		}
		return JobResult{}, nil
	}}
	runner := newTestEngine(t, backend)
	graph, err := workflow.NewWithPolicies([]workflow.Job{
		{ID: "failure", Action: workflow.Command{Path: "failure"}},
		{ID: "pending", Action: workflow.Command{Path: "pending"}},
	}, "", nil, workflow.Policies{AutoCancel: workflow.AutoCancelPolicy{
		OnJobFailure: workflow.AutoCancelOnJobFailureAll,
	}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{Concurrency: 1})
	if err != nil || result.Outcome != OutcomeFailed || result.Jobs[0].Status != StatusFailed ||
		result.Jobs[1].Status != StatusCanceled {
		t.Fatalf("auto-canceled failed run = %#v, %v", result, err)
	}
}

func TestAutoCancelOnFailureCancelsRunningSiblingWithoutChangingFailureOutcome(t *testing.T) {
	backend := resultBackend{run: func(ctx context.Context, invocation JobInvocation) (JobResult, error) {
		if invocation.Job.ID == "failure" {
			return JobResult{ExitCode: 1}, nil
		}
		<-ctx.Done()
		return JobResult{}, ctx.Err()
	}}
	runner := newTestEngine(t, backend)
	graph, err := workflow.NewWithPolicies([]workflow.Job{
		{ID: "failure", Action: workflow.Command{Path: "failure"}},
		{ID: "running", Action: workflow.Command{Path: "running"}},
	}, "", nil, workflow.Policies{AutoCancel: workflow.AutoCancelPolicy{
		OnJobFailure: workflow.AutoCancelOnJobFailureAll,
	}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{Concurrency: 2})
	statuses := make(map[string]JobStatus, len(result.Jobs))
	for _, job := range result.Jobs {
		statuses[job.JobID] = job.Status
	}
	if err != nil || result.Outcome != OutcomeFailed ||
		statuses["failure"] != StatusFailed || statuses["running"] != StatusCanceled {
		t.Fatalf("auto-canceled running sibling = %#v, %v", result, err)
	}
}

func TestCallerCancellationAfterFailureStillReportsCanceled(t *testing.T) {
	failed := make(channelEventSink, 16)
	backend := resultBackend{run: func(ctx context.Context, invocation JobInvocation) (JobResult, error) {
		if invocation.Job.ID == "failure" {
			return JobResult{ExitCode: 1}, nil
		}
		<-ctx.Done()
		return JobResult{}, ctx.Err()
	}}
	runner := newTestEngine(t, backend, Options{Events: failed})
	graph := newWorkflow(t,
		workflow.Job{ID: "failure", Action: workflow.Command{Path: "failure"}},
		workflow.Job{ID: "running", Action: workflow.Command{Path: "running"}},
	)
	executionPlan := plan(t, runner, graph)
	ctx, cancel := context.WithCancel(context.Background())
	resultCh := make(chan RunResult, 1)
	errCh := make(chan error, 1)
	go func() {
		result, err := runner.Run(ctx, executionPlan, RunOptions{Concurrency: 2})
		resultCh <- result
		errCh <- err
	}()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
waitForFailure:
	for {
		select {
		case event := <-failed:
			if event.Type == EventJobFinished && event.JobID == "failure" {
				cancel()
				break waitForFailure
			}
		case <-timer.C:
			t.Fatal("failing job did not finish")
		}
	}
	result := <-resultCh
	err := <-errCh
	statuses := make(map[string]JobStatus, len(result.Jobs))
	for _, job := range result.Jobs {
		statuses[job.JobID] = job.Status
	}
	if err != nil || result.Outcome != OutcomeCanceled ||
		statuses["failure"] != StatusFailed || statuses["running"] != StatusCanceled {
		t.Fatalf("caller-canceled run = %#v, %v", result, err)
	}
}

type manualClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  map[*manualTimer]struct{}
	created chan struct{}
}

type manualTimer struct {
	clock    *manualClock
	channel  chan time.Time
	deadline time.Time
	active   bool
}

func newManualClock() *manualClock {
	return &manualClock{
		now: time.Unix(100, 0), timers: make(map[*manualTimer]struct{}), created: make(chan struct{}, 10),
	}
}

func (clock *manualClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *manualClock) NewTimer(delay time.Duration) Timer {
	clock.mu.Lock()
	timer := &manualTimer{clock: clock, channel: make(chan time.Time, 1), deadline: clock.now.Add(delay), active: true}
	clock.timers[timer] = struct{}{}
	if delay <= 0 {
		timer.active = false
		timer.channel <- clock.now
	}
	clock.mu.Unlock()
	clock.created <- struct{}{}
	return timer
}

func (timer *manualTimer) C() <-chan time.Time { return timer.channel }

func (timer *manualTimer) Stop() bool {
	timer.clock.mu.Lock()
	defer timer.clock.mu.Unlock()
	active := timer.active
	timer.active = false
	return active
}

func (timer *manualTimer) Reset(delay time.Duration) bool {
	timer.clock.mu.Lock()
	defer timer.clock.mu.Unlock()
	select {
	case <-timer.channel:
	default:
	}
	active := timer.active
	timer.deadline = timer.clock.now.Add(delay)
	timer.active = true
	if delay <= 0 {
		timer.active = false
		timer.channel <- timer.clock.now
	}
	return active
}

func (clock *manualClock) Advance(duration time.Duration) {
	clock.mu.Lock()
	clock.now = clock.now.Add(duration)
	for timer := range clock.timers {
		if timer.active && !timer.deadline.After(clock.now) {
			timer.active = false
			select {
			case timer.channel <- clock.now:
			default:
			}
		}
	}
	clock.mu.Unlock()
}

func TestDelayedJobUsesCancellableClockTimer(t *testing.T) {
	clock := newManualClock()
	started := make(chan string, 3)
	releasePrepare := make(chan struct{})
	backend := resultBackend{run: func(_ context.Context, invocation JobInvocation) (JobResult, error) {
		started <- invocation.Job.ID
		if invocation.Job.ID == "prepare" {
			<-releasePrepare
		}
		return JobResult{}, nil
	}}
	runner := newTestEngine(t, backend)
	graph := newWorkflow(t,
		workflow.Job{ID: "prepare", Action: workflow.Command{Path: "prepare"}},
		workflow.Job{ID: "immediate", Action: workflow.Command{Path: "immediate"}},
		workflow.Job{
			ID: "delayed", Action: workflow.Command{Path: "delayed"}, Delay: 10 * time.Minute,
			Dependencies: []workflow.Dependency{{JobID: "prepare", Condition: workflow.OnSuccess}},
		},
	)
	executionPlan := plan(t, runner, graph)
	resultCh := make(chan RunResult, 1)
	errCh := make(chan error, 1)
	go func() {
		result, err := runner.Run(context.Background(), executionPlan, RunOptions{Clock: clock, Concurrency: 2})
		resultCh <- result
		errCh <- err
	}()
	startedJobs := map[string]bool{}
	for len(startedJobs) < 2 {
		select {
		case id := <-started:
			startedJobs[id] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("initial jobs did not start: %v", startedJobs)
		}
	}
	if !startedJobs["prepare"] || !startedJobs["immediate"] {
		t.Fatalf("initial jobs = %v", startedJobs)
	}
	clock.Advance(time.Hour)
	close(releasePrepare)
	select {
	case <-clock.created:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler did not register a delay timer")
	}
	select {
	case id := <-started:
		if id == "delayed" {
			t.Fatal("delayed job started before its timer expired")
		}
		t.Fatalf("unexpected job start after stage readiness: %s", id)
	default:
	}
	clock.Advance(10 * time.Minute)
	select {
	case id := <-started:
		if id != "delayed" {
			t.Fatalf("job started after delay = %q, want delayed", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("delayed job did not start after clock advancement")
	}
	result := <-resultCh
	if err := <-errCh; err != nil || result.Outcome != OutcomeSuccess {
		t.Fatalf("delayed run = %#v, %v", result, err)
	}
}

func TestNewCommitCancelsInterruptibleJobsAndPendingSuccessors(t *testing.T) {
	backend := &supersessionBackend{
		started: make(chan string, 4), release: make(chan struct{}), canceled: make(chan string, 4),
	}
	runner := newTestEngine(t, backend)
	oldGraph, err := workflow.NewWithPolicies([]workflow.Job{
		{ID: "running", Action: workflow.Command{Path: "running"}, Interruptible: true},
		{ID: "pending", Action: workflow.Command{Path: "pending"}, Interruptible: true,
			Dependencies: []workflow.Dependency{{JobID: "running", Condition: workflow.OnSuccess}}},
	}, "", nil, workflow.Policies{AutoCancel: workflow.AutoCancelPolicy{OnNewCommit: workflow.AutoCancelInterruptible}})
	if err != nil {
		t.Fatal(err)
	}
	oldPlan := plan(t, runner, oldGraph)
	coordinator := NewCoordinator()
	oldResult := make(chan RunResult, 1)
	oldErr := make(chan error, 1)
	go func() {
		result, err := runner.Run(context.Background(), oldPlan, RunOptions{
			Coordinator: coordinator, CoordinationScope: "project",
			Supersession: SupersessionContext{Ref: "main", Commit: "old"},
		})
		oldResult <- result
		oldErr <- err
	}()
	select {
	case id := <-backend.started:
		if id != "running" {
			t.Fatalf("started job = %q, want running", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("old run did not start")
	}

	newPlan := plan(t, runner, newWorkflow(t, workflow.Job{ID: "new", Action: workflow.Command{Path: "new"}}))
	_, err = runner.Run(context.Background(), newPlan, RunOptions{
		Coordinator: coordinator, CoordinationScope: "project",
		Supersession: SupersessionContext{Ref: "main", Commit: "new", NewCommit: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	result := <-oldResult
	if err := <-oldErr; err != nil {
		t.Fatal(err)
	}
	statuses := map[string]JobStatus{}
	for _, job := range result.Jobs {
		statuses[job.JobID] = job.Status
	}
	if result.Outcome != OutcomeCanceled || statuses["running"] != StatusCanceled || statuses["pending"] != StatusCanceled {
		t.Fatalf("superseded run = %#v", result)
	}
	if got := <-backend.canceled; got != "running" {
		t.Fatalf("canceled job = %q", got)
	}
	select {
	case id := <-backend.started:
		t.Fatalf("pending successor started after supersession: %s", id)
	default:
	}
}

func TestConservativeSupersessionPreservesRunAfterNonInterruptibleStart(t *testing.T) {
	backend := &supersessionBackend{
		started: make(chan string, 2), release: make(chan struct{}, 2), canceled: make(chan string, 2),
	}
	runner := newTestEngine(t, backend)
	oldGraph, err := workflow.NewWithPolicies([]workflow.Job{{
		ID: "protected", Action: workflow.Command{Path: "protected"}, Interruptible: false,
	}}, "", nil, workflow.Policies{AutoCancel: workflow.AutoCancelPolicy{OnNewCommit: workflow.AutoCancelConservative}})
	if err != nil {
		t.Fatal(err)
	}
	oldPlan := plan(t, runner, oldGraph)
	oldResult := make(chan RunResult, 1)
	oldErr := make(chan error, 1)
	coordinator := NewCoordinator()
	go func() {
		result, err := runner.Run(context.Background(), oldPlan, RunOptions{
			Coordinator: coordinator, CoordinationScope: "project",
			Supersession: SupersessionContext{Ref: "main", Commit: "old"},
		})
		oldResult <- result
		oldErr <- err
	}()
	if id := <-backend.started; id != "protected" {
		t.Fatalf("started job = %q, want protected", id)
	}
	newPlan := plan(t, runner, newWorkflow(t, workflow.Job{ID: "new", Action: workflow.Command{Path: "new"}}))
	if _, err := runner.Run(context.Background(), newPlan, RunOptions{
		Coordinator: coordinator, CoordinationScope: "project",
		Supersession: SupersessionContext{Ref: "main", Commit: "new", NewCommit: true},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-backend.canceled:
		t.Fatalf("non-interruptible job %q was canceled", id)
	default:
	}
	backend.release <- struct{}{}
	result := <-oldResult
	if err := <-oldErr; err != nil || result.Outcome != OutcomeSuccess {
		t.Fatalf("protected run = %#v, %v", result, err)
	}
}

func TestCoordinatorZeroValueAndScopeIsolation(t *testing.T) {
	coordinator := &Coordinator{}
	var first, second int
	leaseA := make(chan *ResourceLease, 1)
	leaseB := make(chan *ResourceLease, 1)
	coordinator.enqueueResource("project-a", "deploy", func() bool { first++; return true }, func(lease *ResourceLease) { leaseA <- lease })
	coordinator.enqueueResource("project-b", "deploy", func() bool { second++; return true }, func(lease *ResourceLease) { leaseB <- lease })
	a, b := <-leaseA, <-leaseB
	if first != 1 || second != 1 {
		t.Fatalf("reserve calls = %d, %d", first, second)
	}
	a.Release()
	b.Release()
}

func TestCoordinatorResourceWaiterCancellationAndFairness(t *testing.T) {
	coordinator := NewCoordinator()
	firstGrant := make(chan *ResourceLease, 1)
	secondGrant := make(chan *ResourceLease, 1)
	otherGrant := make(chan *ResourceLease, 1)
	first := coordinator.enqueueResource("project", "deploy", func() bool { return true }, func(lease *ResourceLease) {
		firstGrant <- lease
	})
	firstLease := <-firstGrant
	second := coordinator.enqueueResource("project", "deploy", func() bool { return true }, func(lease *ResourceLease) {
		secondGrant <- lease
	})
	coordinator.enqueueResource("project", "test", func() bool { return true }, func(lease *ResourceLease) {
		otherGrant <- lease
	})
	otherLease := <-otherGrant
	coordinator.cancelResourceWaiter(second)
	firstLease.Release()
	select {
	case lease := <-secondGrant:
		lease.Release()
		t.Fatal("canceled resource waiter was granted")
	default:
	}
	otherLease.Release()
	coordinator.cancelResourceWaiter(first)
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if len(coordinator.resources) != 0 || len(coordinator.waiters) != 0 {
		t.Fatalf("idle coordinator state leaked: resources=%d waiters=%d", len(coordinator.resources), len(coordinator.waiters))
	}
}

func TestCoordinatorDoesNotBlockOtherKeysWhenOneRunHasNoCapacity(t *testing.T) {
	coordinator := NewCoordinator()
	capacity := false
	blockedGrant := make(chan *ResourceLease, 1)
	readyGrant := make(chan *ResourceLease, 1)
	coordinator.enqueueResource("scope", "blocked", func() bool { return capacity }, func(lease *ResourceLease) {
		blockedGrant <- lease
	})
	coordinator.enqueueResource("scope", "ready", func() bool { return true }, func(lease *ResourceLease) {
		readyGrant <- lease
	})
	readyLease := <-readyGrant
	select {
	case lease := <-blockedGrant:
		lease.Release()
		t.Fatal("resource without execution capacity was granted")
	default:
	}
	readyLease.Release()
	capacity = true
	coordinator.NotifyCapacity()
	select {
	case blockedLease := <-blockedGrant:
		blockedLease.Release()
	case <-time.After(2 * time.Second):
		t.Fatal("resource did not become grantable after capacity returned")
	}
}

func TestResourceGroupCoordinatesOverlappingRunsInCallerScope(t *testing.T) {
	started := make(chan string, 2)
	release := map[string]chan struct{}{
		"run-a": make(chan struct{}), "run-b": make(chan struct{}),
	}
	backend := resultBackend{run: func(ctx context.Context, invocation JobInvocation) (JobResult, error) {
		started <- invocation.Job.ID
		select {
		case <-ctx.Done():
			return JobResult{}, ctx.Err()
		case <-release[invocation.Job.ID]:
			return JobResult{}, nil
		}
	}}
	runner := newTestEngine(t, backend)
	coordinator := NewCoordinator()
	plans := map[string]*Plan{
		"run-a": plan(t, runner, newWorkflow(t, workflow.Job{
			ID: "run-a", Action: workflow.Command{Path: "run-a"}, ResourceGroup: "production",
		})),
		"run-b": plan(t, runner, newWorkflow(t, workflow.Job{
			ID: "run-b", Action: workflow.Command{Path: "run-b"}, ResourceGroup: "production",
		})),
	}
	results := make(map[string]chan RunResult, 2)
	errors := make(map[string]chan error, 2)
	startRun := func(id string) {
		results[id], errors[id] = make(chan RunResult, 1), make(chan error, 1)
		go func() {
			result, err := runner.Run(context.Background(), plans[id], RunOptions{
				Coordinator: coordinator, CoordinationScope: "workspace",
			})
			results[id] <- result
			errors[id] <- err
		}()
	}
	startRun("run-a")
	if id := <-started; id != "run-a" {
		t.Fatalf("first run started %q", id)
	}
	startRun("run-b")
	select {
	case id := <-started:
		t.Fatalf("overlapping run %q bypassed the resource lock", id)
	case <-time.After(25 * time.Millisecond):
	}
	close(release["run-a"])
	select {
	case id := <-started:
		if id != "run-b" {
			t.Fatalf("second run started %q, want run-b", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second run did not acquire the released resource")
	}
	close(release["run-b"])
	for _, id := range []string{"run-a", "run-b"} {
		result := <-results[id]
		if err := <-errors[id]; err != nil || result.Outcome != OutcomeSuccess {
			t.Fatalf("%s result = %#v, %v", id, result, err)
		}
	}
}

func TestResourceGroupSerializesJobsWithoutBlockingOtherGroups(t *testing.T) {
	started := make(chan string, 3)
	release := map[string]chan struct{}{
		"a": make(chan struct{}), "b": make(chan struct{}), "other": make(chan struct{}),
	}
	active := map[string]int{}
	var mu sync.Mutex
	backend := resultBackend{run: func(ctx context.Context, invocation JobInvocation) (JobResult, error) {
		key := invocation.Job.ResourceGroup
		mu.Lock()
		active[key]++
		if active[key] > 1 {
			mu.Unlock()
			return JobResult{}, errors.New("same resource group ran concurrently")
		}
		mu.Unlock()
		started <- invocation.Job.ID
		select {
		case <-ctx.Done():
			mu.Lock()
			active[key]--
			mu.Unlock()
			return JobResult{}, ctx.Err()
		case <-release[invocation.Job.ID]:
		}
		mu.Lock()
		active[key]--
		mu.Unlock()
		return JobResult{}, nil
	}}
	runner := newTestEngine(t, backend)
	graph := newWorkflow(t,
		workflow.Job{ID: "a", Action: workflow.Command{Path: "a"}, ResourceGroup: "shared"},
		workflow.Job{ID: "b", Action: workflow.Command{Path: "b"}, ResourceGroup: "shared"},
		workflow.Job{ID: "other", Action: workflow.Command{Path: "other"}},
	)
	resultCh := make(chan RunResult, 1)
	errCh := make(chan error, 1)
	go func() {
		result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{Concurrency: 2})
		resultCh <- result
		errCh <- err
	}()
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case id := <-started:
			seen[id] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("expected two initial jobs; started %v", seen)
		}
	}
	if seen["a"] == seen["b"] || !seen["other"] {
		t.Fatalf("initial jobs = %v, want one shared-key job and unrelated job", seen)
	}
	close(release["other"])
	select {
	case id := <-started:
		if id == "b" {
			close(release["b"])
			t.Fatal("same resource group started before its active job was released")
		}
	case <-time.After(25 * time.Millisecond):
	}
	close(release["a"])
	select {
	case id := <-started:
		if id != "b" {
			t.Fatalf("queued resource-group job = %q, want b", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued resource-group job did not start")
	}
	close(release["b"])
	result := <-resultCh
	if err := <-errCh; err != nil || result.Outcome != OutcomeSuccess {
		t.Fatalf("resource run = %#v, %v", result, err)
	}
}
