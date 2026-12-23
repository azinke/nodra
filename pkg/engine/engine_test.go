package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

type fakeBackend struct {
	mu            sync.Mutex
	checkError    error
	checkResult   []workflow.Diagnostic
	checks        []string
	executeErrors map[string]error
	exitCodes     map[string][]int
	executeDelay  time.Duration
	executions    []string
	started       chan string
}

func (backend *fakeBackend) Check(_ context.Context, job workflow.Job) ([]workflow.Diagnostic, error) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.checks = append(backend.checks, job.ID)
	return append([]workflow.Diagnostic(nil), backend.checkResult...), backend.checkError
}

func (backend *fakeBackend) Execute(ctx context.Context, invocation JobInvocation, output JobOutput) (JobResult, error) {
	backend.mu.Lock()
	backend.executions = append(backend.executions, invocation.Job.ID)
	codes := backend.exitCodes[invocation.Job.ID]
	exitCode := 0
	if len(codes) >= invocation.Attempt {
		exitCode = codes[invocation.Attempt-1]
	}
	executeErr := backend.executeErrors[invocation.Job.ID]
	executeDelay := backend.executeDelay
	started := backend.started
	backend.mu.Unlock()

	if started != nil {
		started <- invocation.Job.ID
	}
	if executeErr != nil {
		return JobResult{}, executeErr
	}
	select {
	case <-ctx.Done():
		return JobResult{}, ctx.Err()
	default:
	}
	if executeDelay > 0 {
		time.Sleep(executeDelay)
	}
	if _, err := fmt.Fprintf(output.Stdout, "%s\n", invocation.Job.ID); err != nil {
		return JobResult{}, err
	}
	return JobResult{ExitCode: exitCode}, nil
}

type recordingSink struct {
	mu     sync.Mutex
	events []Event
	err    error
}

func (sink *recordingSink) Emit(_ context.Context, event Event) error {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.events = append(sink.events, event)
	return sink.err
}

type contextAwareSink struct{}

func (contextAwareSink) Emit(ctx context.Context, _ Event) error {
	return ctx.Err()
}

func newTestEngine(t *testing.T, backend Backend, options ...Options) Engine {
	t.Helper()
	engineOptions := Options{Backends: map[string]Backend{"fake": backend}}
	if len(options) > 0 {
		engineOptions.Events = options[0].Events
		engineOptions.Output = options[0].Output
	}
	engine, err := New(engineOptions)
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

func newWorkflow(t *testing.T, jobs ...workflow.Job) workflow.Workflow {
	t.Helper()
	result, err := workflow.New(jobs)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestRunReportsDurationForEachRetry(t *testing.T) {
	sink := &recordingSink{}
	runner := newTestEngine(t, &fakeBackend{exitCodes: map[string][]int{"build": {1, 0}}, executeDelay: 20 * time.Millisecond}, Options{Events: sink})
	resolved := plan(t, runner, newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}, Retries: 1}))
	result, err := runner.Run(context.Background(), resolved, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	attempts := result.Jobs[0].Attempts
	if len(attempts) != 2 {
		t.Fatalf("attempts = %#v", attempts)
	}
	var finished []Event
	for _, event := range sink.events {
		if event.Type == EventJobAttemptFinished {
			finished = append(finished, event)
		}
	}
	if len(finished) != len(attempts) {
		t.Fatalf("attempt events = %#v", finished)
	}
	for index, attempt := range attempts {
		if attempt.Duration <= 0 || attempt.Duration != finished[index].Duration {
			t.Errorf("attempt duration %v, event duration %v", attempt.Duration, finished[index].Duration)
		}
	}
}

func plan(t *testing.T, engine Engine, graph workflow.Workflow, jobs ...string) *Plan {
	t.Helper()
	result, err := engine.Plan(context.Background(), PlanRequest{
		Workflow: graph,
		Jobs:     jobs,
		Backend:  "fake",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Plan == nil {
		t.Fatalf("Plan() returned no plan: %#v", result.Diagnostics)
	}
	return result.Plan
}

func TestPlanIncludesDependencyClosureInTopologicalOrder(t *testing.T) {
	backend := &fakeBackend{}
	engine := newTestEngine(t, backend)
	graph := newWorkflow(t,
		workflow.Job{ID: "deploy", Action: workflow.Command{Path: "deploy"}, Dependencies: []workflow.Dependency{{JobID: "test", Condition: workflow.OnSuccess}}},
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build", Env: map[string]string{"MODE": "original"}}, Group: &workflow.Group{Name: "Build!", Order: 4}},
		workflow.Job{ID: "test", Action: workflow.Command{Path: "test"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}}},
	)

	executionPlan := plan(t, engine, graph, "deploy")
	jobs := executionPlan.Jobs()
	got := make([]string, len(jobs))
	for i, job := range jobs {
		got[i] = job.Job().ID
	}
	want := []string{"build", "test", "deploy"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("planned jobs = %v, want %v", got, want)
	}

	jobs[0].job.Action.Path = "mutated"
	jobs[0].job.Action.Env["MODE"] = "mutated"
	jobs[0].job.Group.Name = "mutated"
	if got := executionPlan.Jobs()[0].Job().Action.Path; got != "build" {
		t.Fatalf("Plan.Jobs() exposed internal job; path = %q", got)
	}
	if got := executionPlan.Jobs()[0].Job().Action.Env["MODE"]; got != "original" {
		t.Fatalf("Plan.Jobs() exposed internal environment: %q", got)
	}
	if got := executionPlan.Jobs()[0].Job().Group; got == nil || *got != (workflow.Group{Name: "Build!", Order: 4}) {
		t.Fatalf("Plan.Jobs() exposed internal group: %#v", got)
	}
}

func TestPlanAndRunPreserveWorkflowMetadata(t *testing.T) {
	expand := false
	graph, err := workflow.NewWithMetadata([]workflow.Job{{
		ID: "build", Description: "Compile the application", Action: workflow.Command{Path: "build"},
	}}, "Release", []workflow.VariableDefinition{{
		Name: "TARGET", Description: "Deployment destination", Options: []string{"staging"}, Expand: &expand,
	}})
	if err != nil {
		t.Fatal(err)
	}
	runner := newTestEngine(t, &fakeBackend{})
	executionPlan := plan(t, runner, graph)
	if executionPlan.Name() != "Release" {
		t.Fatalf("plan name = %q", executionPlan.Name())
	}
	variables := executionPlan.Variables()
	if len(variables) != 1 || variables[0].Name != "TARGET" || variables[0].Expand == nil || *variables[0].Expand {
		t.Fatalf("plan variable metadata = %#v", variables)
	}
	job := executionPlan.Jobs()[0].Job()
	if job.Description != "Compile the application" {
		t.Fatalf("planned job description = %q", job.Description)
	}
	variables[0].Options[0] = "mutated"
	if got := executionPlan.Variables()[0].Options[0]; got != "staging" {
		t.Fatalf("Plan.Variables() exposed metadata: %q", got)
	}

	result, err := runner.Run(context.Background(), executionPlan, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.WorkflowName != "Release" || len(result.Variables) != 1 ||
		result.Variables[0].Name != "TARGET" || result.Jobs[0].Description != "Compile the application" {
		t.Fatalf("run result metadata = %#v", result)
	}
}

func TestPlanRequiresBackendCheckAndReturnsDiagnostics(t *testing.T) {
	backend := &fakeBackend{checkResult: []workflow.Diagnostic{{
		Severity: workflow.SeverityError,
		Code:     "backend.unsupported",
		Message:  "unsupported action",
	}}}
	engine := newTestEngine(t, backend)
	graph := newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}})

	result, err := engine.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Plan != nil || len(result.Diagnostics) != 1 || result.Diagnostics[0].JobID != "build" {
		t.Fatalf("Plan() result = %#v, want diagnostic and no plan", result)
	}
}

func TestPlanReportsUnknownBackendOverridesDeterministically(t *testing.T) {
	engine := newTestEngine(t, &fakeBackend{})
	graph := newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}})
	result, err := engine.Plan(context.Background(), PlanRequest{
		Workflow: graph,
		Backend:  "fake",
		BackendOverrides: map[string]string{
			"z-last":   "fake",
			"a-first":  "fake",
			"m-middle": "fake",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, diagnostic := range result.Diagnostics {
		if diagnostic.Code == "plan.backend_override.job_missing" {
			got = append(got, diagnostic.JobID)
		}
	}
	want := []string{"a-first", "m-middle", "z-last"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unknown override diagnostics = %v, want %v", got, want)
	}
}

func TestMissingRunnerBlocksJobAndCompletesRun(t *testing.T) {
	backend := &fakeBackend{}
	sink := &recordingSink{}
	runner, err := New(Options{
		Backends: map[string]Backend{"fake": backend},
		Runners: map[string]RunnerProfile{
			"other-tag": {Backend: "fake", Concurrency: 1, RunUntagged: true, Tags: []string{"other"}},
		},
		Events: sink,
	})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t,
		workflow.Job{ID: "blocked", Action: workflow.Command{Path: "blocked"}, Tags: []string{"required"}, Delay: time.Hour},
		workflow.Job{ID: "manual_blocked", Action: workflow.Command{Path: "manual"}, Tags: []string{"missing"}, Manual: true},
		workflow.Job{ID: "success_path", Action: workflow.Command{Path: "must-not-run"}, Dependencies: []workflow.Dependency{
			{JobID: "blocked", Condition: workflow.OnSuccess},
		}},
		workflow.Job{ID: "always_path", Action: workflow.Command{Path: "always"}, Dependencies: []workflow.Dependency{
			{JobID: "blocked", Condition: workflow.Always},
		}},
	)
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph})
	if err != nil {
		t.Fatal(err)
	}
	if planned.Plan == nil || len(planned.Plan.Jobs()) != 4 {
		t.Fatalf("plan omitted blocked jobs: %#v", planned)
	}
	foundWarning := false
	for _, diagnostic := range planned.Diagnostics {
		if diagnostic.Code == "plan.runner.no_match" && diagnostic.Severity == workflow.SeverityWarning &&
			diagnostic.JobID == "blocked" {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("missing no-matching-runner warning: %#v", planned.Diagnostics)
	}
	backend.mu.Lock()
	checks := append([]string(nil), backend.checks...)
	backend.mu.Unlock()
	if !reflect.DeepEqual(checks, []string{"success_path", "always_path"}) {
		t.Fatalf("backend checks = %v, want blocked job excluded", checks)
	}
	if got := NewPlanSnapshot(planned.Plan).Jobs[0].BlockedReason; got == "" {
		t.Fatal("plan snapshot omitted blocked reason")
	}

	result, err := runner.Run(context.Background(), planned.Plan, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	statuses := make(map[string]JobStatus, len(result.Jobs))
	for _, job := range result.Jobs {
		statuses[job.JobID] = job.Status
		if job.JobID == "blocked" && job.BlockedReason == "" {
			t.Fatal("run result omitted blocked reason")
		}
	}
	if statuses["blocked"] != StatusBlocked || statuses["manual_blocked"] != StatusBlocked ||
		statuses["success_path"] != StatusSkipped ||
		statuses["always_path"] != StatusSuccess || result.Outcome != OutcomeIncomplete {
		t.Fatalf("run did not complete with expected blocked behavior: %#v", result)
	}
	backend.mu.Lock()
	executions := append([]string(nil), backend.executions...)
	backend.mu.Unlock()
	if !reflect.DeepEqual(executions, []string{"always_path"}) {
		t.Fatalf("backend executions = %v, want only always_path", executions)
	}
	if len(sink.events) == 0 {
		t.Fatal("run emitted no events")
	}
	last := sink.events[len(sink.events)-1]
	if last.Type != EventRunFinished || last.Outcome != OutcomeIncomplete {
		t.Fatalf("last event = %#v, want completed incomplete run", last)
	}
}

func TestBlockedJobAdvancesWhileExecutionSlotsAreFull(t *testing.T) {
	backend := &gatedBackend{started: make(chan struct{}), release: make(chan struct{})}
	events := make(eventChannel, 16)
	runner := newTestEngine(t, backend, Options{Events: events})
	graph := newWorkflow(t,
		workflow.Job{ID: "running", Action: workflow.Command{Path: "running"}},
		workflow.Job{ID: "blocked", Action: workflow.Command{Path: "blocked"}, Tags: []string{"missing"}},
		workflow.Job{ID: "always", Action: workflow.Command{Path: "always"}, Dependencies: []workflow.Dependency{
			{JobID: "blocked", Condition: workflow.Always},
		}},
	)
	executionPlan := plan(t, runner, graph)
	resultCh := make(chan RunResult, 1)
	errCh := make(chan error, 1)
	go func() {
		result, err := runner.Run(context.Background(), executionPlan, RunOptions{Concurrency: 1})
		resultCh <- result
		errCh <- err
	}()
	select {
	case <-backend.started:
	case <-time.After(time.Second):
		t.Fatal("runnable job did not start")
	}
	for {
		select {
		case event := <-events:
			if event.Type == EventJobFinished && event.JobID == "blocked" && event.Status == StatusBlocked {
				close(backend.release)
				result := <-resultCh
				if err := <-errCh; err != nil {
					t.Fatal(err)
				}
				if result.Outcome != OutcomeIncomplete || result.Jobs[1].Status != StatusBlocked ||
					result.Jobs[2].Status != StatusSuccess {
					t.Fatalf("run after blocked progression = %#v", result)
				}
				return
			}
		case <-time.After(time.Second):
			close(backend.release)
			t.Fatal("blocked job did not finish while execution slots were full")
		}
	}
}

func TestRunRetriesAllowedFailureAndAppliesDependencyTruthTable(t *testing.T) {
	backend := &fakeBackend{exitCodes: map[string][]int{"build": {1, 1}}}
	sink := &recordingSink{}
	engine := newTestEngine(t, backend, Options{Events: sink})
	graph := newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}, AllowFailure: true, Retries: 1},
		workflow.Job{ID: "success_path", Action: workflow.Command{Path: "true"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}}},
		workflow.Job{ID: "failure_path", Action: workflow.Command{Path: "true"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnFailure}}},
		workflow.Job{ID: "always_path", Action: workflow.Command{Path: "true"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.Always}}},
	)

	result, err := engine.Run(context.Background(), plan(t, engine, graph), RunOptions{Concurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]JobStatus, len(result.Jobs))
	for _, job := range result.Jobs {
		got[job.JobID] = job.Status
	}
	want := map[string]JobStatus{
		"build":        StatusFailed,
		"success_path": StatusSuccess,
		"failure_path": StatusSkipped,
		"always_path":  StatusSuccess,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("job statuses = %#v, want %#v", got, want)
	}
	if result.Outcome != OutcomeSuccess {
		t.Fatalf("run outcome = %q, want success", result.Outcome)
	}
	for _, job := range result.Jobs {
		if job.JobID == "build" && len(job.Attempts) != 2 {
			t.Fatalf("build attempts = %d, want 2", len(job.Attempts))
		}
	}
	for i, event := range sink.events {
		if event.Sequence != uint64(i+1) {
			t.Fatalf("event sequence at index %d = %d", i, event.Sequence)
		}
	}
}

func TestRunFailureConditionAndManualGate(t *testing.T) {
	backend := &fakeBackend{exitCodes: map[string][]int{"build": {1}}}
	engine := newTestEngine(t, backend)
	graph := newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}},
		workflow.Job{ID: "recovery", Action: workflow.Command{Path: "recover"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnFailure}}},
	)

	result, err := engine.Run(context.Background(), plan(t, engine, graph), RunOptions{Concurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]JobStatus, len(result.Jobs))
	for _, job := range result.Jobs {
		got[job.JobID] = job.Status
	}
	if got["recovery"] != StatusSuccess {
		t.Fatalf("job statuses = %#v", got)
	}
	if result.Outcome != OutcomeFailed {
		t.Fatalf("run outcome = %q, want failed", result.Outcome)
	}
}

func TestRunAnyFailureDependencyGroup(t *testing.T) {
	backend := &fakeBackend{exitCodes: map[string][]int{"failed": {1}}}
	engine := newTestEngine(t, backend)
	graph := newWorkflow(t,
		workflow.Job{ID: "failed", Action: workflow.Command{Path: "false"}},
		workflow.Job{ID: "passed", Action: workflow.Command{Path: "true"}},
		workflow.Job{ID: "recover", Action: workflow.Command{Path: "recover"}, Dependencies: []workflow.Dependency{
			{JobID: "failed", Condition: workflow.OnFailure, AnyOf: true},
			{JobID: "passed", Condition: workflow.OnFailure, AnyOf: true},
		}},
	)
	result, err := engine.Run(context.Background(), plan(t, engine, graph), RunOptions{Concurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	if result.Jobs[2].Status != StatusSuccess {
		t.Fatalf("recovery job status = %q, want success", result.Jobs[2].Status)
	}
}

func TestAllowFailureManualGateSatisfiesSuccessDependency(t *testing.T) {
	engine := newTestEngine(t, &fakeBackend{})
	graph := newWorkflow(t,
		workflow.Job{ID: "approval", Action: workflow.Command{Path: "approve"}, Manual: true, AllowFailure: true},
		workflow.Job{ID: "next", Action: workflow.Command{Path: "next"}, Dependencies: []workflow.Dependency{
			{JobID: "approval", Condition: workflow.OnSuccess},
		}},
	)
	result, err := engine.Run(context.Background(), plan(t, engine, graph), RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != OutcomeSuccess || result.Jobs[0].Status != StatusManual || result.Jobs[1].Status != StatusSuccess {
		t.Fatalf("manual stage statuses = %#v", result.Jobs)
	}
}

func TestManualGateProducesIncompleteOutcome(t *testing.T) {
	engine := newTestEngine(t, &fakeBackend{})
	graph := newWorkflow(t,
		workflow.Job{ID: "approval", Action: workflow.Command{Path: "approve"}, Manual: true},
		workflow.Job{ID: "after_approval", Action: workflow.Command{Path: "after"}, Dependencies: []workflow.Dependency{{JobID: "approval", Condition: workflow.Always}}},
	)
	result, err := engine.Run(context.Background(), plan(t, engine, graph), RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != OutcomeIncomplete {
		t.Fatalf("run outcome = %q, want incomplete", result.Outcome)
	}
	if result.Jobs[0].Status != StatusManual || result.Jobs[1].Status != StatusSuccess {
		t.Fatalf("job statuses = %#v", result.Jobs)
	}

	approved, err := engine.Run(context.Background(), plan(t, engine, graph), RunOptions{
		ApprovedManualJobs: []string{"approval"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if approved.Outcome != OutcomeSuccess || approved.Jobs[0].Status != StatusSuccess {
		t.Fatalf("approved run = %#v, want successful approval", approved)
	}
}

func TestRunCancellationAndOutputErrorsAreSurfaced(t *testing.T) {
	t.Run("caller deadline", func(t *testing.T) {
		backend := &blockingBackend{started: make(chan struct{})}
		runner := newTestEngine(t, backend, Options{Events: contextAwareSink{}})
		executionPlan := plan(t, runner, newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}}))
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		result, err := runner.Run(ctx, executionPlan, RunOptions{})
		if err != nil || result.Outcome != OutcomeCanceled || result.Jobs[0].Status != StatusCanceled {
			t.Fatalf("caller deadline is cancellation, not infrastructure failure: %#v %v", result, err)
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		backend := &blockingBackend{started: make(chan struct{})}
		engine := newTestEngine(t, backend, Options{Events: contextAwareSink{}})
		graph := newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}})
		executionPlan := plan(t, engine, graph)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan RunResult, 1)
		errs := make(chan error, 1)
		go func() {
			result, err := engine.Run(ctx, executionPlan, RunOptions{})
			done <- result
			errs <- err
		}()
		select {
		case <-backend.started:
		case <-time.After(time.Second):
			cancel()
			t.Fatal("backend did not start")
		}
		cancel()
		select {
		case result := <-done:
			if result.Outcome != OutcomeCanceled {
				t.Fatalf("run outcome = %q, want canceled", result.Outcome)
			}
			if err := <-errs; err != nil {
				t.Fatalf("Run() error = %v, want nil for cancellation", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Run() did not return after cancellation")
		}
	})

	t.Run("writer error", func(t *testing.T) {
		for _, returnContextError := range []bool{false, true} {
			t.Run(fmt.Sprintf("return_context_error_%t", returnContextError), func(t *testing.T) {
				writeErr := errors.New("disk full")
				backend := &waitingForCancellationBackend{returnContextError: returnContextError}
				engine := newTestEngine(t, backend, Options{Output: func(context.Context, JobIdentity) (JobOutput, error) {
					return JobOutput{Stdout: failingWriter{err: writeErr}, Stderr: io.Discard}, nil
				}})
				graph := newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}})
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				result, err := engine.Run(ctx, plan(t, engine, graph), RunOptions{})
				if !errors.Is(err, writeErr) {
					t.Fatalf("Run() error = %v, want %v", err, writeErr)
				}
				if result.Outcome != OutcomeFailed {
					t.Fatalf("run outcome = %q, want failed", result.Outcome)
				}
			})
		}
	})

	t.Run("output failure cancels sibling jobs", func(t *testing.T) {
		writeErr := errors.New("output sink failed")
		backend := &siblingCancellationBackend{
			ready:   make(chan string, 2),
			release: make(chan struct{}),
		}
		engine := newTestEngine(t, backend, Options{Output: func(_ context.Context, identity JobIdentity) (JobOutput, error) {
			if identity.JobID == "broken" {
				return JobOutput{Stdout: failingWriter{err: writeErr}}, nil
			}
			return JobOutput{Stdout: io.Discard}, nil
		}})
		graph := newWorkflow(t,
			workflow.Job{ID: "broken", Action: workflow.Command{Path: "broken"}},
			workflow.Job{ID: "sibling", Action: workflow.Command{Path: "sibling"}},
		)
		executionPlan := plan(t, engine, graph)
		resultCh := make(chan RunResult, 1)
		errorCh := make(chan error, 1)
		go func() {
			result, err := engine.Run(context.Background(), executionPlan, RunOptions{Concurrency: 2})
			resultCh <- result
			errorCh <- err
		}()
		for range 2 {
			select {
			case <-backend.ready:
			case <-time.After(time.Second):
				t.Fatal("both jobs did not start")
			}
		}
		close(backend.release)
		select {
		case result := <-resultCh:
			if err := <-errorCh; !errors.Is(err, writeErr) {
				t.Fatalf("Run() error = %v, want %v", err, writeErr)
			}
			if result.Outcome != OutcomeFailed {
				t.Fatalf("run outcome = %q, want failed", result.Outcome)
			}
			if result.Jobs[0].Status != StatusFailed || result.Jobs[1].Status != StatusCanceled {
				t.Fatalf("job statuses = %#v, want failed writer job and canceled sibling", result.Jobs)
			}
		case <-time.After(time.Second):
			t.Fatal("Run() did not return after output failure")
		}
	})
}

func TestDependencySatisfiedTruthTable(t *testing.T) {
	tests := []struct {
		condition workflow.Condition
		status    JobStatus
		allowed   bool
		want      bool
	}{
		{workflow.OnSuccess, StatusSuccess, false, true},
		{workflow.OnSuccess, StatusFailed, true, true},
		{workflow.OnSuccess, StatusFailed, false, false},
		{workflow.OnSuccess, StatusSkipped, false, false},
		{workflow.OnSuccessOrSkipped, StatusSuccess, false, true},
		{workflow.OnSuccessOrSkipped, StatusReused, false, true},
		{workflow.OnSuccessOrSkipped, StatusSkipped, false, true},
		{workflow.OnSuccessOrSkipped, StatusFailed, true, true},
		{workflow.OnSuccessOrSkipped, StatusFailed, false, false},
		{workflow.OnSuccessOrSkipped, StatusManual, true, true},
		{workflow.OnSuccessOrSkipped, StatusManual, false, false},
		{workflow.OnSuccessOrSkipped, StatusBlocked, false, false},
		{workflow.OnSuccessOrSkipped, StatusCanceled, false, false},
		{workflow.OnSuccessOrSkipped, StatusPending, false, false},
		{workflow.OnFailure, StatusFailed, false, true},
		{workflow.OnFailure, StatusFailed, true, false},
		{workflow.OnFailure, StatusSuccess, false, false},
		{workflow.Always, StatusSkipped, false, true},
		{workflow.Always, StatusManual, false, true},
		{workflow.Always, StatusRunning, false, false},
	}
	for _, test := range tests {
		if got := DependencySatisfied(test.condition, test.status, test.allowed); got != test.want {
			t.Errorf("DependencySatisfied(%q, %q, %t) = %t, want %t", test.condition, test.status, test.allowed, got, test.want)
		}
	}
}

func TestSuccessOrSkippedDependenciesStopAtUnsuccessfulJobs(t *testing.T) {
	for _, test := range []struct {
		name   string
		build  workflow.Job
		exit   int
		status JobStatus
		unit   JobStatus
		notify JobStatus
		deploy JobStatus
	}{
		{"success", workflow.Job{}, 0, StatusSuccess, StatusSuccess, StatusSkipped, StatusSuccess},
		{"failed", workflow.Job{}, 1, StatusFailed, StatusSkipped, StatusSuccess, StatusSkipped},
		{"blocking manual", workflow.Job{Manual: true}, 0, StatusManual, StatusSkipped, StatusSkipped, StatusSkipped},
		{"blocked", workflow.Job{Tags: []string{"missing"}}, 0, StatusBlocked, StatusSkipped, StatusSkipped, StatusSkipped},
		{"skipped", workflow.Job{SkipReason: "never runs"}, 0, StatusSkipped, StatusSkipped, StatusSkipped, StatusSuccess},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner := newTestEngine(t, &fakeBackend{exitCodes: map[string][]int{"build": {test.exit}}})
			build := test.build
			build.ID, build.Action = "build", workflow.Command{Path: "build"}
			graph := newWorkflow(t, build,
				workflow.Job{ID: "unit", Action: workflow.Command{Path: "unit"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}}},
				workflow.Job{ID: "notify", Action: workflow.Command{Path: "notify"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnFailure, AnyOf: true}}},
				workflow.Job{ID: "deploy", Action: workflow.Command{Path: "deploy"}, Dependencies: []workflow.Dependency{
					{JobID: "build", Condition: workflow.OnSuccessOrSkipped},
					{JobID: "unit", Condition: workflow.OnSuccessOrSkipped},
					{JobID: "notify", Condition: workflow.OnSuccessOrSkipped},
				}},
			)
			result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got := make(map[string]JobStatus, len(result.Jobs))
			for _, job := range result.Jobs {
				got[job.JobID] = job.Status
			}
			want := map[string]JobStatus{"build": test.status, "unit": test.unit, "notify": test.notify, "deploy": test.deploy}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("job statuses = %#v, want %#v", got, want)
			}
		})
	}
}

func TestSkipReasonSkipsJobWithoutAttempt(t *testing.T) {
	backend := &fakeBackend{}
	runner := newTestEngine(t, backend)
	graph := newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}},
		workflow.Job{ID: "never", Action: workflow.Command{Path: "never"}, SkipReason: "never runs", Manual: true, Dependencies: []workflow.Dependency{
			{JobID: "build", Condition: workflow.OnSuccess},
		}},
	)
	executionPlan := plan(t, runner, graph)
	if got := NewPlanSnapshot(executionPlan).Jobs[1].SkipReason; got != "never runs" {
		t.Fatalf("plan snapshot skip reason = %q", got)
	}
	result, err := runner.Run(context.Background(), executionPlan, RunOptions{ApprovedManualJobs: []string{"never"}})
	if err != nil {
		t.Fatal(err)
	}
	if job := result.Jobs[1]; result.Outcome != OutcomeSuccess || job.Status != StatusSkipped ||
		job.SkipReason != "never runs" || len(job.Attempts) != 0 {
		t.Fatalf("run result = %#v", result)
	}
	if !reflect.DeepEqual(backend.executions, []string{"build"}) {
		t.Fatalf("backend executions = %v, want only build", backend.executions)
	}
}

type blockingBackend struct {
	started chan struct{}
}

type gatedBackend struct {
	started chan struct{}
	release chan struct{}
}

func (*gatedBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (backend *gatedBackend) Execute(ctx context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
	if invocation.Job.ID != "running" {
		return JobResult{}, nil
	}
	close(backend.started)
	select {
	case <-backend.release:
		return JobResult{}, nil
	case <-ctx.Done():
		return JobResult{}, ctx.Err()
	}
}

type eventChannel chan Event

func (events eventChannel) Emit(_ context.Context, event Event) error {
	events <- event
	return nil
}

func (backend *blockingBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (backend *blockingBackend) Execute(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
	close(backend.started)
	<-ctx.Done()
	return JobResult{}, ctx.Err()
}

type waitingForCancellationBackend struct {
	returnContextError bool
}

func (waitingForCancellationBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (backend waitingForCancellationBackend) Execute(ctx context.Context, _ JobInvocation, output JobOutput) (JobResult, error) {
	_, err := output.Stdout.Write([]byte("output"))
	if err == nil {
		return JobResult{}, errors.New("expected output writer failure")
	}
	<-ctx.Done()
	if backend.returnContextError {
		return JobResult{}, ctx.Err()
	}
	return JobResult{}, nil
}

type siblingCancellationBackend struct {
	ready   chan string
	release chan struct{}
}

func (backend *siblingCancellationBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (backend *siblingCancellationBackend) Execute(ctx context.Context, invocation JobInvocation, output JobOutput) (JobResult, error) {
	backend.ready <- invocation.Job.ID
	<-backend.release
	if invocation.Job.ID == "broken" {
		_, _ = output.Stdout.Write([]byte("fail"))
	}
	<-ctx.Done()
	return JobResult{}, ctx.Err()
}

type failingWriter struct {
	err error
}

func (writer failingWriter) Write([]byte) (int, error) {
	return 0, writer.err
}

func TestRunOutputsUseCallerWriters(t *testing.T) {
	var stdout bytes.Buffer
	backend := &fakeBackend{}
	engine := newTestEngine(t, backend, Options{Output: func(context.Context, JobIdentity) (JobOutput, error) {
		return JobOutput{Stdout: &stdout}, nil
	}})
	graph := newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}})
	if _, err := engine.Run(context.Background(), plan(t, engine, graph), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); got != "build\n" {
		t.Fatalf("stdout = %q, want %q", got, "build\n")
	}
}

func TestRunCapsConcurrencyAtPlannedJobCount(t *testing.T) {
	engine := newTestEngine(t, &fakeBackend{})
	graph := newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}})
	result, err := engine.Run(context.Background(), plan(t, engine, graph), RunOptions{
		Concurrency: int(^uint(0) >> 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != OutcomeSuccess {
		t.Fatalf("run outcome = %q, want success", result.Outcome)
	}
}

func TestRunSurfacesEventAndBackendErrors(t *testing.T) {
	t.Run("event sink", func(t *testing.T) {
		sinkErr := errors.New("event consumer failed")
		backend := &fakeBackend{}
		engine := newTestEngine(t, backend, Options{Events: &recordingSink{err: sinkErr}})
		graph := newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}})
		result, err := engine.Run(context.Background(), plan(t, engine, graph), RunOptions{})
		if !errors.Is(err, sinkErr) {
			t.Fatalf("Run() error = %v, want %v", err, sinkErr)
		}
		if result.Outcome != OutcomeFailed || len(backend.executions) != 0 {
			t.Fatalf("run result = %#v, executions = %v", result, backend.executions)
		}
	})

	t.Run("backend infrastructure", func(t *testing.T) {
		backendErr := errors.New("backend unavailable")
		backend := &fakeBackend{
			executeErrors: map[string]error{"build": backendErr},
		}
		engine := newTestEngine(t, backend)
		graph := newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}, Retries: 3})
		result, err := engine.Run(context.Background(), plan(t, engine, graph), RunOptions{})
		if !errors.Is(err, backendErr) {
			t.Fatalf("Run() error = %v, want %v", err, backendErr)
		}
		if result.Outcome != OutcomeFailed || len(result.Jobs[0].Attempts) != 1 {
			t.Fatalf("run result = %#v, want a single failed attempt", result)
		}
	})
}
