package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

type extensionBackend struct {
	execute func(context.Context, JobInvocation, JobOutput) (JobResult, error)
	check   func(workflow.Job) error
}

func (backend extensionBackend) Check(_ context.Context, job workflow.Job) ([]workflow.Diagnostic, error) {
	if backend.check != nil {
		return nil, backend.check(job)
	}
	return nil, nil
}

func (backend extensionBackend) Execute(ctx context.Context, invocation JobInvocation, output JobOutput) (JobResult, error) {
	return backend.execute(ctx, invocation, output)
}

func extensionEngine(t *testing.T, backend Backend, options Options) Engine {
	t.Helper()
	options.Backends = map[string]Backend{"fake": backend}
	runner, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

func TestRunnerAllTagsIdentityAndOverrides(t *testing.T) {
	runner := extensionEngine(t, &fakeBackend{}, Options{Runners: map[string]RunnerProfile{
		"a": {Backend: "fake", Tags: []string{"linux"}, Concurrency: 1},
		"b": {Backend: "fake", Tags: []string{"linux", "x64"}, Concurrency: 1, Workflows: []string{"/trusted/config"}},
	}})
	graph, err := workflow.NewWithName([]workflow.Job{{ID: "build", Tags: []string{"linux", "x64"}, Action: workflow.Command{Path: "build"}}}, "/trusted/config")
	if err != nil {
		t.Fatal(err)
	}
	request := PlanRequest{Workflow: graph, Backend: "fake"}
	for _, identity := range []string{"", "/untrusted/config"} {
		request.WorkflowIdentity = identity
		result, err := runner.Plan(context.Background(), request)
		if err != nil || result.Plan != nil || !hasErrors(result.Diagnostics) {
			t.Fatalf("workflow-authored name bypassed controller identity: %#v %v", result, err)
		}
	}
	request.WorkflowIdentity = "/trusted/config"
	result, err := runner.Plan(context.Background(), request)
	if err != nil || result.Plan == nil || result.Plan.Jobs()[0].Runner() != "b" {
		t.Fatalf("all-tag placement: %#v %v", result, err)
	}
	request.BackendOverrides = map[string]string{"build": "missing"}
	result, err = runner.Plan(context.Background(), request)
	if err != nil || result.Plan != nil {
		t.Fatalf("override bypassed profiles: %#v %v", result, err)
	}
}

func TestRunRechecksRunnerRestrictionsAcrossEngineInstances(t *testing.T) {
	graph := newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Path: "run"}})
	plain := extensionEngine(t, &fakeBackend{}, Options{})
	unrestrictedPlan := plan(t, plain, graph)
	profile := RunnerProfile{Backend: "fake", RunUntagged: true, Concurrency: 1}
	profiled := extensionEngine(t, &fakeBackend{}, Options{Runners: map[string]RunnerProfile{"runner": profile}})
	result, err := profiled.Run(context.Background(), unrestrictedPlan, RunOptions{})
	if err != nil || result.Outcome != OutcomeFailed || !hasErrors(result.Diagnostics) {
		t.Fatalf("unprofiled plan bypassed runtime routing: %#v %v", result, err)
	}
	routedPlan := plan(t, profiled, graph)
	profile.Workflows = []string{"/other"}
	restricted := extensionEngine(t, &fakeBackend{}, Options{Runners: map[string]RunnerProfile{"runner": profile}})
	result, err = restricted.Run(context.Background(), routedPlan, RunOptions{})
	if err != nil || result.Outcome != OutcomeFailed || !hasErrors(result.Diagnostics) {
		t.Fatalf("plan bypassed changed restrictions: %#v %v", result, err)
	}
	result, err = plain.Run(context.Background(), routedPlan, RunOptions{})
	if err != nil || result.Outcome != OutcomeFailed || !hasErrors(result.Diagnostics) {
		t.Fatalf("missing runtime profile was accepted: %#v %v", result, err)
	}
}

func TestRunnerFallbackPlacementAndRecheck(t *testing.T) {
	ctx := context.Background()
	graph := newWorkflow(t, workflow.Job{ID: "job", Tags: []string{"new"}, Action: workflow.Command{Path: "run"}})
	backend := &fakeBackend{}
	profile := RunnerProfile{Backend: "fake", Tags: []string{"known"}, Concurrency: 1}
	options := Options{Runners: map[string]RunnerProfile{"configured": profile}, FallbackBackend: "fake"}
	runner := extensionEngine(t, backend, options)
	request := PlanRequest{Workflow: graph, Backend: "fake"}
	planned, err := runner.Plan(ctx, request)
	if err != nil || planned.Plan == nil || !planned.Plan.Jobs()[0].Fallback() ||
		planned.Plan.Jobs()[0].Runner() != "" || len(planned.Diagnostics) != 1 ||
		planned.Diagnostics[0].Code != "plan.runner.fallback" {
		t.Fatalf("fallback placement: %#v %v", planned, err)
	}
	if !NewPlanSnapshot(planned.Plan).Jobs[0].RunnerFallback {
		t.Fatal("snapshot omitted fallback placement")
	}
	result, err := runner.Run(ctx, planned.Plan, RunOptions{})
	if err != nil || result.Outcome != OutcomeSuccess || len(backend.executions) != 1 {
		t.Fatalf("fallback execution: %#v %v", result, err)
	}
	request.BackendOverrides = map[string]string{"job": "other"}
	overridden, err := runner.Plan(ctx, request)
	if err != nil || overridden.Plan == nil || overridden.Plan.Jobs()[0].Fallback() || overridden.Plan.Jobs()[0].BlockedReason() == "" {
		t.Fatalf("fallback ignored unmatched backend override: %#v %v", overridden, err)
	}
	request.BackendOverrides = nil
	request.Backend = "other"
	overridden, err = runner.Plan(ctx, request)
	if err != nil || overridden.Plan == nil || overridden.Plan.Jobs()[0].Fallback() || overridden.Plan.Jobs()[0].BlockedReason() == "" {
		t.Fatalf("fallback ignored default backend: %#v %v", overridden, err)
	}
	request.Backend = "fake"

	profile.Tags = []string{"new"}
	options.Runners["configured"] = profile
	matching := extensionEngine(t, &fakeBackend{}, options)
	result, err = matching.Run(ctx, planned.Plan, RunOptions{})
	if err != nil || result.Outcome != OutcomeFailed || !hasErrors(result.Diagnostics) {
		t.Fatalf("fallback plan bypassed newly matching profile: %#v %v", result, err)
	}
	matched, err := matching.Plan(ctx, request)
	if err != nil || matched.Plan == nil || matched.Plan.Jobs()[0].Runner() != "configured" || matched.Plan.Jobs()[0].Fallback() {
		t.Fatalf("matching profile not preferred: %#v %v", matched, err)
	}
	options.FallbackBackend = ""
	strict := extensionEngine(t, &fakeBackend{}, options)
	result, err = strict.Run(ctx, planned.Plan, RunOptions{})
	if err != nil || result.Outcome != OutcomeFailed || !hasErrors(result.Diagnostics) {
		t.Fatalf("fallback plan bypassed disabled fallback: %#v %v", result, err)
	}

	profile.Workflows = []string{"/trusted"}
	options.FallbackBackend = "fake"
	options.Runners["configured"] = profile
	restricted := extensionEngine(t, &fakeBackend{}, options)
	resultPlan, err := restricted.Plan(ctx, request)
	if err != nil || resultPlan.Plan != nil || !hasErrors(resultPlan.Diagnostics) {
		t.Fatalf("fallback bypassed workflow restrictions: %#v %v", resultPlan, err)
	}
	request.BackendOverrides = map[string]string{"job": "other"}
	resultPlan, err = restricted.Plan(ctx, request)
	if err != nil || resultPlan.Plan != nil || !hasErrors(resultPlan.Diagnostics) {
		t.Fatalf("fallback bypassed backend override: %#v %v", resultPlan, err)
	}
}

func TestRunnerFallbackRechecksBackendAcrossEngines(t *testing.T) {
	backends := map[string]Backend{"first": &fakeBackend{}, "second": &fakeBackend{}}
	first, err := New(Options{Backends: backends, FallbackBackend: "first"})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t, workflow.Job{ID: "job", Tags: []string{"new"}, Action: workflow.Command{Path: "run"}})
	planned, err := first.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "first"})
	if err != nil || planned.Plan == nil {
		t.Fatalf("fallback plan: %#v %v", planned, err)
	}
	second, err := New(Options{Backends: backends, FallbackBackend: "second"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := second.Run(context.Background(), planned.Plan, RunOptions{})
	if err != nil || result.Outcome != OutcomeFailed || !hasErrors(result.Diagnostics) {
		t.Fatalf("changed fallback backend was accepted: %#v %v", result, err)
	}
}

func TestRunnerFallbackForUntaggedJobs(t *testing.T) {
	runner := extensionEngine(t, &fakeBackend{}, Options{
		FallbackBackend: "fake",
		Runners:         map[string]RunnerProfile{"tagged": {Backend: "fake", Tags: []string{"known"}, Concurrency: 1}},
	})
	graph := newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Path: "run"}})
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
	if err != nil || planned.Plan == nil || !planned.Plan.Jobs()[0].Fallback() ||
		len(planned.Diagnostics) != 1 || planned.Diagnostics[0].Code != "plan.runner.fallback" {
		t.Fatalf("untagged fallback: %#v %v", planned, err)
	}
	result, err := runner.Run(context.Background(), planned.Plan, RunOptions{})
	if err != nil || result.Outcome != OutcomeSuccess {
		t.Fatalf("untagged fallback run: %#v %v", result, err)
	}
}

func TestRunnerFallbackDoesNotBypassUnsupportedMatch(t *testing.T) {
	unsupported := &fakeBackend{checkResult: []workflow.Diagnostic{{Severity: workflow.SeverityError, Code: "backend.image", Message: "images unavailable"}}}
	runner, err := New(Options{
		Backends: map[string]Backend{"automatic": &fakeBackend{}, "unsupported": unsupported},
		Runners: map[string]RunnerProfile{
			"configured": {Backend: "unsupported", Tags: []string{"linux"}, Concurrency: 1},
		},
		FallbackBackend: "automatic",
	})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t, workflow.Job{ID: "job", Tags: []string{"linux"}, Action: workflow.Command{Path: "run"}})
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "automatic"})
	if err != nil || planned.Plan != nil || !hasErrors(planned.Diagnostics) {
		t.Fatalf("unsupported match fell back: %#v %v", planned, err)
	}
}

func TestRunnerFallbackChecksBackendCapabilities(t *testing.T) {
	backend := &fakeBackend{checkResult: []workflow.Diagnostic{{Severity: workflow.SeverityError, Code: "backend.unsupported", Message: "unsupported"}}}
	runner := extensionEngine(t, backend, Options{FallbackBackend: "fake"})
	graph := newWorkflow(t, workflow.Job{ID: "job", Tags: []string{"new"}, Action: workflow.Command{Path: "run"}})
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
	if err != nil || planned.Plan != nil || !hasErrors(planned.Diagnostics) || len(backend.checks) != 1 {
		t.Fatalf("fallback ignored backend capabilities: %#v %v", planned, err)
	}
}

func TestRunnerFallbackDoesNotBypassBusyMatch(t *testing.T) {
	configured, automatic := &fakeBackend{}, &fakeBackend{}
	runner, err := New(Options{
		Backends: map[string]Backend{"automatic": automatic, "configured": configured},
		Runners: map[string]RunnerProfile{
			"configured": {Backend: "configured", Tags: []string{"linux"}, Concurrency: 1},
		},
		FallbackBackend: "automatic",
	})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t, workflow.Job{ID: "job", Tags: []string{"linux"}, Action: workflow.Command{Path: "run"}})
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "automatic"})
	if err != nil || planned.Plan == nil || planned.Plan.Jobs()[0].Fallback() {
		t.Fatalf("configured placement: %#v %v", planned, err)
	}
	_, release, err := runner.(*engine).acquireRunner(context.Background(), []string{"configured"}, JobIdentity{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release(false)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result, err := runner.Run(ctx, planned.Plan, RunOptions{})
	if err != nil || result.Outcome != OutcomeCanceled || len(automatic.executions) != 0 || len(result.Jobs[0].Attempts) != 0 {
		t.Fatalf("busy match fell back: %#v %v", result, err)
	}
}

func TestRunnerFallbackInMappedChild(t *testing.T) {
	child := newWorkflow(t, workflow.Job{ID: "child", Tags: []string{"new"}, Action: workflow.Command{Path: "run"}})
	runner := extensionEngine(t, &fakeBackend{}, Options{
		FallbackBackend: "fake",
		ChildWorkspaces: map[string]ChildWorkspace{"project": {Workspaces: newFakeWorkspaces(t)}},
	})
	graph := newWorkflow(t, workflow.Job{ID: "bridge", Trigger: &workflow.Trigger{
		Workflow: &child, Workspace: "project", Strategy: "mirror",
	}})
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
	if err != nil || planned.Plan == nil || !planned.Plan.Jobs()[0].Child().Jobs()[0].Fallback() {
		t.Fatalf("mapped child fallback placement: %#v %v", planned, err)
	}
	result, err := runner.Run(context.Background(), planned.Plan, RunOptions{})
	if err != nil || result.Outcome != OutcomeSuccess {
		t.Fatalf("mapped child fallback execution: %#v %v", result, err)
	}
}

func TestRunnerFiltersBackendCapabilitiesBeforeChoosing(t *testing.T) {
	unsupported := &fakeBackend{checkResult: []workflow.Diagnostic{{Severity: workflow.SeverityError, Code: "backend.image", Message: "images unavailable"}}}
	capable := &fakeBackend{}
	runner, err := New(Options{
		Backends: map[string]Backend{"unsupported": unsupported, "capable": capable},
		Runners: map[string]RunnerProfile{
			"a": {Backend: "unsupported", Tags: []string{"linux"}, Concurrency: 1},
			"b": {Backend: "capable", Tags: []string{"linux"}, Concurrency: 1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t, workflow.Job{ID: "job", Tags: []string{"linux"}, Action: workflow.Command{Path: "run", Image: "image"}})
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph})
	if err != nil || planned.Plan == nil || hasErrors(planned.Diagnostics) || planned.Plan.Jobs()[0].Runner() != "b" {
		t.Fatalf("capable matching runner ignored: %#v %v", planned, err)
	}
	result, err := runner.Run(context.Background(), planned.Plan, RunOptions{})
	if err != nil || result.Outcome != OutcomeSuccess || result.Jobs[0].Runner != "b" || len(unsupported.executions) != 0 {
		t.Fatalf("capability-filtered execution: %#v %v", result, err)
	}
}

func TestRunnerCapacitySharedAndSpillsToIdleMatch(t *testing.T) {
	started, release := make(chan struct{}, 2), make(chan struct{})
	backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
		started <- struct{}{}
		select {
		case <-release:
			return JobResult{}, nil
		case <-ctx.Done():
			return JobResult{}, ctx.Err()
		}
	}}
	profile := RunnerProfile{Backend: "fake", RunUntagged: true, Concurrency: 1, QueueLimit: 1, QueueTimeout: time.Second}
	runner := extensionEngine(t, backend, Options{Runners: map[string]RunnerProfile{"a": profile, "b": profile}})
	resolved := plan(t, runner, newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Path: "run"}}))
	results := make(chan RunResult, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	run := func() {
		result, err := runner.Run(ctx, resolved, RunOptions{Concurrency: 1})
		if err != nil {
			t.Error(err)
		}
		results <- result
	}
	go run()
	<-started
	go run()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("second matching runner stayed idle")
	}
	close(release)
	first, second := <-results, <-results
	if first.Outcome != OutcomeSuccess || second.Outcome != OutcomeSuccess || first.Jobs[0].Runner == second.Jobs[0].Runner {
		t.Fatalf("shared capacity/spillover: %#v %#v", first, second)
	}
}

func TestRunnerBoundedQueueTimeoutAndCancellation(t *testing.T) {
	profile := RunnerProfile{Backend: "fake", RunUntagged: true, Concurrency: 1, QueueLimit: 1, QueueTimeout: 30 * time.Millisecond}
	runner := extensionEngine(t, &fakeBackend{}, Options{Runners: map[string]RunnerProfile{"runner": profile}}).(*engine)
	_, release, err := runner.acquireRunner(context.Background(), []string{"runner"}, JobIdentity{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := release(false); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	canceled := make(chan error, 1)
	go func() {
		_, _, err := runner.acquireRunner(ctx, []string{"runner"}, JobIdentity{}, nil)
		canceled <- err
	}()
	deadline := time.After(time.Second)
	for {
		runner.runnerMu.Lock()
		waiting := runner.runners["runner"].waiting
		runner.runnerMu.Unlock()
		if waiting == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("runner did not queue")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	fullCtx, cancelFull := context.WithTimeout(context.Background(), 10*time.Millisecond)
	_, _, fullErr := runner.acquireRunner(fullCtx, []string{"runner"}, JobIdentity{}, nil)
	cancelFull()
	if !errors.Is(fullErr, context.DeadlineExceeded) {
		t.Fatalf("job outside full queue did not stay pending: %v", fullErr)
	}
	cancel()
	if err := <-canceled; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}
	if _, _, err := runner.acquireRunner(context.Background(), []string{"runner"}, JobIdentity{}, nil); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout = %v", err)
	}
}

func TestRunnerWaitsForRootCapacityWithoutUsingRunnerQueue(t *testing.T) {
	profile := RunnerProfile{Backend: "fake", RunUntagged: true, Concurrency: 1}
	runner := extensionEngine(t, &fakeBackend{}, Options{Runners: map[string]RunnerProfile{"runner": profile}}).(*engine)
	root := &rootExecution{slots: make(chan struct{}, 1)}
	root.slots <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, release, err := runner.acquireRunner(ctx, []string{"runner"}, JobIdentity{}, root)
		if err == nil {
			err = release(false)
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("runner did not wait for root capacity: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	<-root.slots
	if err := <-done; err != nil {
		t.Fatalf("available runner failed while waiting for root capacity: %v", err)
	}
}

func TestOrderedStepsRetryWholeJobAndInheritDefaults(t *testing.T) {
	var paths []string
	backend := extensionBackend{execute: func(_ context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
		command := invocation.Job.Action
		paths = append(paths, command.Path)
		if command.Image != "image" || command.Env["SHARED"] != "yes" || command.Env["OVERRIDE"] != "step" {
			t.Errorf("missing defaults/step precedence: %#v", command)
		}
		if command.Path == "second" && invocation.Attempt == 1 {
			return JobResult{ExitCode: 7}, nil
		}
		return JobResult{}, nil
	}}
	runner := extensionEngine(t, backend, Options{})
	graph := newWorkflow(t, workflow.Job{ID: "job", Retries: 1, Action: workflow.Command{Image: "image", Env: map[string]string{"SHARED": "yes", "OVERRIDE": "default"}},
		Steps: []workflow.Step{{Command: workflow.Command{Path: "first", Env: map[string]string{"OVERRIDE": "step"}}}, {Command: workflow.Command{Path: "second", Env: map[string]string{"OVERRIDE": "step"}}}, {Command: workflow.Command{Path: "third", Env: map[string]string{"OVERRIDE": "step"}}}}})
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
	if err != nil || result.Outcome != OutcomeSuccess || len(result.Jobs[0].Attempts) != 2 || !reflect.DeepEqual(paths, []string{"first", "second", "first", "second", "third"}) {
		t.Fatalf("whole job retry: %#v %v %v", result, err, paths)
	}
}

func TestServicesRejectStepsAndPreSourceHooks(t *testing.T) {
	for _, test := range []struct {
		name  string
		steps []workflow.Step
		hooks *workflow.Hooks
	}{
		{name: "steps", steps: []workflow.Step{{Command: workflow.Command{Path: "sh"}}}},
		{name: "pre-source hooks", hooks: &workflow.Hooks{PreGetSources: []workflow.Command{{Path: "sh"}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner := extensionEngine(t, &fakeBackend{}, Options{})
			graph := newWorkflow(t, workflow.Job{
				ID: "job", Action: workflow.Command{Path: "sh", Image: "client"},
				Services: []workflow.Service{{Image: "postgres"}}, Steps: test.steps, Hooks: test.hooks,
			})
			result, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
			if err != nil || result.Plan != nil {
				t.Fatalf("plan = %#v, %v", result, err)
			}
			for _, diagnostic := range result.Diagnostics {
				if diagnostic.Code == "plan.services.unsupported" {
					return
				}
			}
			t.Fatalf("missing service lifecycle diagnostic: %#v", result.Diagnostics)
		})
	}
}

func TestServiceTimeoutPreservesCleanupFailure(t *testing.T) {
	var calls atomic.Int32
	backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
		calls.Add(1)
		<-ctx.Done()
		return JobResult{}, fmt.Errorf("%w: service removal failed", ErrWorkspaceBusy)
	}}
	runner := extensionEngine(t, backend, Options{})
	graph := newWorkflow(t, workflow.Job{
		ID: "job", Action: workflow.Command{Path: "sh", Image: "client", Timeout: 50 * time.Millisecond},
		Services: []workflow.Service{{Image: "postgres"}}, Retries: 1,
		RetryPolicy: &workflow.RetryPolicy{When: []workflow.FailureKind{workflow.FailureJobTimeout}},
	})
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
	if !errors.Is(err, ErrWorkspaceBusy) || len(result.Jobs[0].Attempts) != 1 ||
		finalFailureKind(&result.Jobs[0]) != workflow.FailureInfrastructure || calls.Load() != 1 {
		t.Fatalf("cleanup failure = %#v, %v, calls=%d", result, err, calls.Load())
	}
}

func TestChildServiceTimeoutPreservesCleanupFailure(t *testing.T) {
	for _, test := range []struct {
		name        string
		cleanupFail bool
		wantErr     error
		wantFailure workflow.FailureKind
		wantCalls   int32
	}{
		{name: "cleanup failure", cleanupFail: true, wantErr: ErrWorkspaceBusy, wantFailure: workflow.FailureInfrastructure, wantCalls: 1},
		{name: "ordinary timeout", wantFailure: workflow.FailureJobTimeout, wantCalls: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
				calls.Add(1)
				<-ctx.Done()
				if test.cleanupFail {
					return JobResult{}, fmt.Errorf("%w: service removal failed", ErrWorkspaceBusy)
				}
				return JobResult{}, ctx.Err()
			}}
			runner := extensionEngine(t, backend, Options{})
			child := newWorkflow(t, workflow.Job{
				ID: "job", Action: workflow.Command{Path: "sh", Image: "client"},
				Services: []workflow.Service{{Image: "postgres"}},
			})
			parent := newWorkflow(t, workflow.Job{
				ID: "trigger", Action: workflow.Command{Timeout: 50 * time.Millisecond},
				Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}, Retries: 1,
				RetryPolicy: &workflow.RetryPolicy{When: []workflow.FailureKind{workflow.FailureJobTimeout}},
			})
			result, err := runner.Run(context.Background(), plan(t, runner, parent), RunOptions{})
			if !errors.Is(err, test.wantErr) || len(result.Jobs[0].Attempts) != int(test.wantCalls) ||
				finalFailureKind(&result.Jobs[0]) != test.wantFailure || calls.Load() != test.wantCalls {
				t.Fatalf("child timeout = %#v, %v, calls=%d", result, err, calls.Load())
			}
		})
	}
}

func TestStepsShareTimeoutAndStopAfterFailure(t *testing.T) {
	var calls atomic.Int32
	backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
		calls.Add(1)
		select {
		case <-time.After(35 * time.Millisecond):
			return JobResult{}, nil
		case <-ctx.Done():
			return JobResult{}, ctx.Err()
		}
	}}
	runner := extensionEngine(t, backend, Options{})
	graph := newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Timeout: 55 * time.Millisecond},
		Steps: []workflow.Step{{Command: workflow.Command{Path: "one"}}, {Command: workflow.Command{Path: "two"}}, {Command: workflow.Command{Path: "three"}}}})
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
	if err != nil || result.Outcome != OutcomeFailed || finalFailureKind(&result.Jobs[0]) != workflow.FailureJobTimeout || calls.Load() != 2 {
		t.Fatalf("shared timeout: %#v %v calls=%d", result, err, calls.Load())
	}
}

func TestRunHonorsPreassignedRunIDs(t *testing.T) {
	const rootID, childID = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	child := newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Path: "child"}})
	parent := newWorkflow(t,
		workflow.Job{ID: "assigned", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror", RunID: childID}},
		workflow.Job{ID: "generated", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}},
	)
	runner := extensionEngine(t, &fakeBackend{}, Options{})
	result, err := runner.Run(context.Background(), plan(t, runner, parent), RunOptions{RunID: rootID})
	if err != nil || result.ID != rootID || len(result.Children) != 2 {
		t.Fatalf("root run ID: %#v %v", result, err)
	}
	ids := map[string]string{}
	for _, run := range result.Children {
		ids[run.ParentJobID] = run.ID
	}
	if ids["assigned"] != childID || ids["generated"] == rootID || !workflow.ValidRunID(ids["generated"]) {
		t.Fatalf("child run IDs: %v", ids)
	}
	if _, err := runner.Run(context.Background(), plan(t, runner, child), RunOptions{RunID: "ABC"}); err == nil {
		t.Fatal("invalid run ID was accepted")
	}
	if _, err := runner.Run(context.Background(), plan(t, runner, parent), RunOptions{RunID: childID}); err == nil {
		t.Fatal("child run ID equal to the root run ID was accepted")
	}
	if _, err := runner.Run(context.Background(), nil, RunOptions{RunID: rootID}); err == nil {
		t.Fatal("nil plan was accepted")
	}
	duplicate := newWorkflow(t,
		workflow.Job{ID: "a", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror", RunID: childID}},
		workflow.Job{ID: "b", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror", RunID: childID}},
	)
	if _, err := runner.Run(context.Background(), plan(t, runner, duplicate), RunOptions{}); err == nil {
		t.Fatal("duplicate child run IDs were accepted")
	}
}

func TestChildPipelineUsesSameCapacityAndDoesNotInheritApprovals(t *testing.T) {
	child := newWorkflow(t, workflow.Job{ID: "same", Action: workflow.Command{Path: "child"}}, workflow.Job{ID: "approval", Manual: true, Action: workflow.Command{Path: "manual"}})
	parent := newWorkflow(t, workflow.Job{ID: "same", Manual: true, Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}})
	sink := &recordingSink{}
	runner := extensionEngine(t, &fakeBackend{}, Options{Events: sink, Runners: map[string]RunnerProfile{"one": {Backend: "fake", RunUntagged: true, Concurrency: 1}}})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := runner.Run(ctx, plan(t, runner, parent), RunOptions{Concurrency: 1, ApprovedManualJobs: []string{"same"}})
	if err != nil || result.Outcome != OutcomeIncomplete || len(result.Children) != 1 || result.Children[0].ParentRunID != result.ID || result.Children[0].ParentJobID != "same" || result.Children[0].Jobs[1].Status != StatusManual {
		t.Fatalf("child deadlock/approval/parentage: %#v %v", result, err)
	}
	foundChildEvent := false
	for _, event := range sink.events {
		if event.ParentRunID == result.ID && event.RunID == result.Children[0].ID {
			foundChildEvent = true
		}
	}
	if !foundChildEvent {
		t.Fatal("child log lifecycle events were not emitted")
	}
}

func TestRetryOfManualTriggerStartsFreshChild(t *testing.T) {
	child := newWorkflow(t, workflow.Job{ID: "child", Action: workflow.Command{Path: "child"}})
	parent := newWorkflow(t, workflow.Job{
		ID: "trigger", Manual: true, Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"},
	})
	runner := extensionEngine(t, &fakeBackend{}, Options{})
	planned := plan(t, runner, parent)
	first, err := runner.Run(context.Background(), planned, RunOptions{})
	if err != nil || first.Jobs[0].Status != StatusManual || len(first.Children) != 0 {
		t.Fatalf("initial manual trigger: %#v %v", first, err)
	}
	result, err := runner.Run(context.Background(), planned, RunOptions{
		ApprovedManualJobs: []string{"trigger"},
		Retry: &RetryState{
			SourceRunID: first.ID,
			Jobs:        []RetryJob{{JobID: "trigger", Status: StatusManual}},
		},
	})
	if err != nil || result.Outcome != OutcomeSuccess || len(result.Children) != 1 ||
		result.Children[0].Outcome != OutcomeSuccess || result.Children[0].Jobs[0].Status != StatusSuccess {
		t.Fatalf("retry of manual trigger: %#v %v", result, err)
	}
}

func TestRetryWarnsWhenReusedJobDependsOnRetriedJob(t *testing.T) {
	backend := &fakeBackend{exitCodes: map[string][]int{"build": {1}}}
	runner := extensionEngine(t, backend, Options{})
	graph := newWorkflow(t,
		workflow.Job{ID: "build", AllowFailure: true, Action: workflow.Command{Path: "build"}},
		workflow.Job{ID: "test", Action: workflow.Command{Path: "test"},
			Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}}},
	)
	planned := plan(t, runner, graph)
	first, err := runner.Run(context.Background(), planned, RunOptions{})
	if err != nil || first.Jobs[0].Status != StatusFailed || first.Jobs[1].Status != StatusSuccess {
		t.Fatalf("initial run: %#v %v", first, err)
	}
	backend.exitCodes["build"] = []int{0}
	result, err := runner.Run(context.Background(), planned, RunOptions{
		Retry: &RetryState{SourceRunID: first.ID, Jobs: []RetryJob{
			{JobID: "build", Status: StatusFailed, AllowedFailure: true},
			{JobID: "test", Status: StatusSuccess},
		}},
	})
	if err != nil || result.Outcome != OutcomeSuccess || result.Jobs[0].Status != StatusSuccess ||
		result.Jobs[1].Status != StatusReused {
		t.Fatalf("retry: %#v %v", result, err)
	}
	for _, diagnostic := range result.Diagnostics {
		if diagnostic.JobID == "test" && strings.Contains(diagnostic.Message, `depends on retried job "build"`) {
			return
		}
	}
	t.Fatalf("missing warning for stale reused output: %#v", result.Diagnostics)
}

func TestChildBlockedRunnerPropagatesBlockedStatusToTrigger(t *testing.T) {
	child := newWorkflow(t, workflow.Job{ID: "build", Tags: []string{"missing"}, Action: workflow.Command{Path: "build"}})
	parent := newWorkflow(t, workflow.Job{
		ID: "trigger", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"},
	})
	runner := extensionEngine(t, &fakeBackend{}, Options{})
	result, err := runner.Run(context.Background(), plan(t, runner, parent), RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != OutcomeIncomplete || len(result.Children) != 1 ||
		result.Jobs[0].Status != StatusBlocked || !strings.Contains(result.Jobs[0].BlockedReason, "child job \"build\" is blocked") ||
		result.Children[0].Jobs[0].Status != StatusBlocked {
		t.Fatalf("child blocked state was not propagated: %#v", result)
	}
}

func TestChildStrategiesPropagateFailureAndWarnForLocalDefault(t *testing.T) {
	for _, strategy := range []string{"", "mirror", "depend"} {
		t.Run(strategy, func(t *testing.T) {
			child := newWorkflow(t, workflow.Job{ID: "child", Action: workflow.Command{Path: "run"}})
			parent := newWorkflow(t, workflow.Job{ID: "parent", Trigger: &workflow.Trigger{Workflow: &child, Strategy: strategy}})
			runner := extensionEngine(t, &fakeBackend{exitCodes: map[string][]int{"child": {7}}}, Options{})
			planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: parent, Backend: "fake"})
			if err != nil || planned.Plan == nil {
				t.Fatalf("plan %#v %v", planned, err)
			}
			warned := false
			for _, item := range planned.Diagnostics {
				if item.Code == "plan.trigger.local_sync" {
					warned = true
				}
			}
			if warned != (strategy == "") {
				t.Fatalf("local default strategy warning: %#v", planned.Diagnostics)
			}
			result, err := runner.Run(context.Background(), planned.Plan, RunOptions{Concurrency: 1})
			if err != nil || result.Outcome != OutcomeFailed || len(result.Children) != 1 || result.Children[0].Outcome != OutcomeFailed || result.Jobs[0].Status != StatusFailed {
				t.Fatalf("child failure propagation %#v %v", result, err)
			}
		})
	}
}

func TestChildSecretsRequireIndependentGrantsAndCancelDrains(t *testing.T) {
	child := newWorkflow(t, workflow.Job{ID: "secret", Action: workflow.Command{Path: "run"}, Secrets: map[string]string{"token": "TOKEN"}})
	parent := newWorkflow(t, workflow.Job{ID: "parent", Trigger: &workflow.Trigger{Workflow: &child}})
	runner := extensionEngine(t, &fakeBackend{}, Options{})
	rejected, err := runner.Plan(context.Background(), PlanRequest{Workflow: parent, Backend: "fake"})
	if err != nil || rejected.Plan != nil || !hasErrors(rejected.Diagnostics) {
		t.Fatalf("child secrets silently inherited: %#v %v", rejected, err)
	}
	started, finished := make(chan struct{}), make(chan struct{})
	backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
		close(started)
		<-ctx.Done()
		close(finished)
		return JobResult{}, ctx.Err()
	}}
	runner = extensionEngine(t, backend, Options{})
	child = newWorkflow(t, workflow.Job{ID: "work", Action: workflow.Command{Path: "run"}})
	parent = newWorkflow(t, workflow.Job{ID: "parent", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "depend"}})
	ctx, cancel := context.WithCancel(context.Background())
	results := make(chan RunResult, 1)
	go func() {
		result, _ := runner.Run(ctx, plan(t, runner, parent), RunOptions{Concurrency: 1})
		results <- result
	}()
	<-started
	cancel()
	select {
	case result := <-results:
		select {
		case <-finished:
		default:
			t.Fatal("child escaped root lifetime")
		}
		if result.Outcome != OutcomeCanceled || len(result.Children) != 1 || result.Children[0].Outcome != OutcomeCanceled {
			t.Fatalf("child cancellation: %#v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("child cancellation deadlocked")
	}
}

func TestExplicitChildSecretGrantsAreIndependentSnapshots(t *testing.T) {
	provider := &testSecrets{}
	backend := extensionBackend{execute: func(_ context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
		if len(invocation.Secrets["TOKEN"].Reveal()) == 0 || len(invocation.Secrets) != 1 {
			return JobResult{}, errors.New("independent child grant missing")
		}
		return JobResult{}, nil
	}}
	runner := extensionEngine(t, backend, Options{Secrets: provider})
	child := newWorkflow(t, workflow.Job{ID: "private", Action: workflow.Command{Path: "run"}, Secrets: map[string]string{"binding": "TOKEN"}})
	parent := newWorkflow(t, workflow.Job{ID: "trigger", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}})
	request := PlanRequest{Workflow: parent, Backend: "fake", ChildSecretGrants: map[string][]SecretGrant{
		"trigger": {{JobID: "private", Binding: "binding", Ref: secret.Ref{Scope: "default", Name: "child"}}},
	}}
	planned, err := runner.Plan(context.Background(), request)
	if err != nil || planned.Plan == nil {
		t.Fatalf("explicit child grant rejected: %#v %v", planned, err)
	}
	request.ChildSecretGrants["trigger"][0].Ref.Name = "changed"
	result, err := runner.Run(context.Background(), planned.Plan, RunOptions{Concurrency: 1})
	if err != nil || result.Outcome != OutcomeSuccess || len(provider.calls) != 1 || provider.calls[0].Name != "child" {
		t.Fatalf("child grant snapshot: %#v %v refs=%v", result, err, provider.calls)
	}
	request.ChildSecretGrants["missing"] = request.ChildSecretGrants["trigger"]
	rejected, err := runner.Plan(context.Background(), request)
	if err != nil || rejected.Plan != nil || !hasErrors(rejected.Diagnostics) {
		t.Fatalf("unknown child grant key accepted: %#v %v", rejected, err)
	}
}

func TestSingleTriggerCanUseRequestedChildFanout(t *testing.T) {
	started, release := make(chan struct{}, 4), make(chan struct{})
	backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
		started <- struct{}{}
		select {
		case <-release:
			return JobResult{}, nil
		case <-ctx.Done():
			return JobResult{}, ctx.Err()
		}
	}}
	runner := extensionEngine(t, backend, Options{})
	child := newWorkflow(t,
		workflow.Job{ID: "one", Action: workflow.Command{Path: "run"}},
		workflow.Job{ID: "two", Action: workflow.Command{Path: "run"}},
		workflow.Job{ID: "three", Action: workflow.Command{Path: "run"}},
		workflow.Job{ID: "four", Action: workflow.Command{Path: "run"}},
	)
	parent := newWorkflow(t, workflow.Job{ID: "only", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}})
	resolved := plan(t, runner, parent)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	results := make(chan RunResult, 1)
	go func() { result, _ := runner.Run(ctx, resolved, RunOptions{Concurrency: 4}); results <- result }()
	for i := 0; i < 4; i++ {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("root job count incorrectly capped child concurrency")
		}
	}
	close(release)
	if result := <-results; result.Outcome != OutcomeSuccess {
		t.Fatalf("fanout: %#v", result)
	}
}

func TestNestedChildrenShareRootLimitAndResourceCoordinator(t *testing.T) {
	var active, maxActive atomic.Int32
	backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
		count := active.Add(1)
		for old := maxActive.Load(); count > old && !maxActive.CompareAndSwap(old, count); old = maxActive.Load() {
		}
		defer active.Add(-1)
		select {
		case <-ctx.Done():
			return JobResult{}, ctx.Err()
		case <-time.After(10 * time.Millisecond):
			return JobResult{}, nil
		}
	}}
	runner := extensionEngine(t, backend, Options{})
	child := newWorkflow(t, workflow.Job{ID: "one", ResourceGroup: "deploy", Action: workflow.Command{Path: "one"}}, workflow.Job{ID: "two", ResourceGroup: "deploy", Action: workflow.Command{Path: "two"}})
	parent := newWorkflow(t, workflow.Job{ID: "a", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}}, workflow.Job{ID: "b", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := runner.Run(ctx, plan(t, runner, parent), RunOptions{Concurrency: 2})
	if err != nil || result.Outcome != OutcomeSuccess || len(result.Children) != 2 || maxActive.Load() != 1 {
		t.Fatalf("resource group not shared across child tree: %#v %v max=%d", result, err, maxActive.Load())
	}
}

func TestTriggerResourceGroupSerializesCompleteChildren(t *testing.T) {
	var active, maximum atomic.Int32
	backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
		count := active.Add(1)
		for old := maximum.Load(); count > old && !maximum.CompareAndSwap(old, count); old = maximum.Load() {
		}
		defer active.Add(-1)
		select {
		case <-ctx.Done():
			return JobResult{}, ctx.Err()
		case <-time.After(10 * time.Millisecond):
			return JobResult{}, nil
		}
	}}
	runner := extensionEngine(t, backend, Options{})
	child := newWorkflow(t, workflow.Job{ID: "child", Action: workflow.Command{Path: "run"}})
	graph := newWorkflow(t,
		workflow.Job{ID: "a", ResourceGroup: "pipeline", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}},
		workflow.Job{ID: "b", ResourceGroup: "pipeline", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}},
	)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := runner.Run(ctx, plan(t, runner, graph), RunOptions{Concurrency: 2})
	if err != nil || result.Outcome != OutcomeSuccess || len(result.Children) != 2 || maximum.Load() != 1 {
		t.Fatalf("trigger group did not hold through child completion: %#v %v maximum=%d", result, err, maximum.Load())
	}
}

func TestCoverageRedactionChunkBoundariesAndLastAttempt(t *testing.T) {
	var output bytes.Buffer
	backend := extensionBackend{execute: func(_ context.Context, invocation JobInvocation, out JobOutput) (JobResult, error) {
		for _, chunk := range []string{"coverage ", "9", "9", "%\n", "coverage 8", "4.25", "%\n"} {
			if _, err := io.WriteString(out.Stdout, chunk); err != nil {
				return JobResult{}, err
			}
		}
		if invocation.Attempt == 1 {
			return JobResult{ExitCode: 1}, nil
		}
		_, err := io.WriteString(out.Stdout, "coverage 76.5%")
		return JobResult{}, err
	}}
	runner := extensionEngine(t, backend, Options{Output: func(context.Context, JobIdentity) (JobOutput, error) { return JobOutput{Stdout: &output}, nil }})
	graph := newWorkflow(t, workflow.Job{ID: "job", Retries: 1, Action: workflow.Command{Path: "run"}, Coverage: `coverage [0-9.]+%`})
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
	if err != nil || result.Jobs[0].Coverage == nil || *result.Jobs[0].Coverage != 76.5 {
		t.Fatalf("coverage: %#v %v", result, err)
	}
	registry := &redactions{}
	registry.add([]byte("99"))
	var redacted bytes.Buffer
	out, tracked := outputWriters(JobOutput{Stdout: &redacted}, nil)
	out, collector := coverageOutput(`coverage [0-9.]+%`, out)
	out, finish := registry.wrap(out)
	for _, chunk := range []string{"coverage 9", "9%\n"} {
		if _, err := io.WriteString(out.Stdout, chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(finish(), tracked.stdout.Error()); err != nil {
		t.Fatal(err)
	}
	value, err := collector.finish()
	if err != nil || value != nil || strings.Contains(redacted.String(), "99") {
		t.Fatalf("coverage consumed secret before redaction: %v %v %q", value, err, redacted.String())
	}
}

func TestCommandPreviewIsRedactedAndExcludedFromCoverage(t *testing.T) {
	var stdout, diagnostics bytes.Buffer
	backend := extensionBackend{execute: func(_ context.Context, _ JobInvocation, out JobOutput) (JobResult, error) {
		_, err := io.WriteString(out.Stdout, "coverage 75%\n")
		return JobResult{}, err
	}}
	runner := extensionEngine(t, backend, Options{
		Secrets: &testSecrets{},
		Output: func(context.Context, JobIdentity) (JobOutput, error) {
			return JobOutput{Stdout: &stdout, Preview: &diagnostics}, nil
		},
	})
	graph := newWorkflow(t, workflow.Job{
		ID: "job", Action: workflow.Command{Path: "run", Preview: "coverage 99% credential-1\necho second"},
		Coverage: `coverage [0-9]+%`, Secrets: map[string]string{"binding": "TOKEN"},
	})
	planned, err := runner.Plan(context.Background(), PlanRequest{
		Workflow: graph, Backend: "fake",
		SecretGrants: []SecretGrant{{JobID: "job", Binding: "binding", Ref: secret.Ref{Scope: "default", Name: "token"}}},
	})
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan = %#v, error = %v", planned, err)
	}
	result, err := runner.Run(context.Background(), planned.Plan, RunOptions{})
	if err != nil || result.Jobs[0].Coverage == nil || *result.Jobs[0].Coverage != 75 ||
		diagnostics.String() != "$ coverage 99% [REDACTED]\n$ echo second\n" {
		t.Fatalf("coverage=%#v diagnostics=%q error=%v", result.Jobs[0].Coverage, diagnostics.String(), err)
	}
}

func TestCommandPreviewFailureStopsExecution(t *testing.T) {
	writeErr := errors.New("preview write failed")
	executed := false
	backend := stepsBackend{Backend: extensionBackend{execute: func(context.Context, JobInvocation, JobOutput) (JobResult, error) {
		executed = true
		return JobResult{}, nil
	}}}
	_, err := backend.Execute(context.Background(), JobInvocation{Job: workflow.Job{
		Action: workflow.Command{Path: "run"},
	}}, JobOutput{Preview: failingWriter{err: writeErr}})
	if !errors.Is(err, writeErr) || !errors.Is(err, ErrExecutionNotStarted) || executed {
		t.Fatalf("error=%v executed=%t", err, executed)
	}
}

func TestRuntimeCommandPreviewsAreInterleavedWithOutput(t *testing.T) {
	var stdout, previews bytes.Buffer
	backend := stepsBackend{Backend: extensionBackend{execute: func(_ context.Context, _ JobInvocation, output JobOutput) (JobResult, error) {
		for _, chunk := range []string{
			"prefix", runtimePreviewMarker[:5], runtimePreviewMarker[5:] + "1",
			"\nfirst output\n", runtimePreviewMarker + "99\n", runtimePreviewMarker + "i1\nsecond output\n",
		} {
			if _, err := io.WriteString(output.Stdout, chunk); err != nil {
				return JobResult{}, err
			}
		}
		return JobResult{}, nil
	}}}
	_, err := backend.Execute(context.Background(), JobInvocation{Job: workflow.Job{
		Action: workflow.Command{
			Path: "run", Preview: "echo first\necho second", PreviewAtRuntime: true,
			PreviewLineStarts: []int{1, 2}, PreviewLineEnds: []int{1, 2},
		},
	}}, JobOutput{Stdout: &stdout, Preview: &previews})
	if err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "prefixfirst output\nsecond output\n" ||
		previews.String() != "\n$ echo first\n$ echo second\n" {
		t.Fatalf("stdout=%q previews=%q", stdout.String(), previews.String())
	}
}

func TestRuntimeCommandPreviewsRepeatWhenEntryIsRevisited(t *testing.T) {
	var combined bytes.Buffer
	backend := stepsBackend{Backend: extensionBackend{execute: func(_ context.Context, _ JobInvocation, output JobOutput) (JobResult, error) {
		// A multi-line user eval on line 2 reports $LINENO 3 before line 3 runs.
		for _, line := range []string{"1", "2", "3", "2", "3", "3"} {
			if _, err := io.WriteString(output.Stdout, runtimePreviewMarker+line+"\nout "+line+"\n"); err != nil {
				return JobResult{}, err
			}
		}
		return JobResult{}, nil
	}}}
	_, err := backend.Execute(context.Background(), JobInvocation{Job: workflow.Job{
		Action: workflow.Command{
			Path: "run", Preview: "a\nb\nc", PreviewAtRuntime: true,
			PreviewLineStarts: []int{1, 2, 3}, PreviewLineEnds: []int{1, 2, 3},
		},
	}}, JobOutput{Stdout: &combined, Preview: &combined})
	if err != nil {
		t.Fatal(err)
	}
	want := "$ a\nout 1\n$ b\nout 2\n$ c\nout 3\n$ b\nout 2\n$ c\nout 3\nout 3\n"
	if combined.String() != want {
		t.Fatalf("output = %q, want %q", combined.String(), want)
	}
}

func TestCoverageOversizedLineIsBoundedAndReported(t *testing.T) {
	out, collector := coverageOutput(`coverage [0-9.]+%`, JobOutput{Stdout: io.Discard, Stderr: io.Discard})
	_, _ = io.WriteString(out.Stdout, strings.Repeat("x", maxCoverageLine*3)+"coverage 99%\ncoverage 42%\n")
	value, err := collector.finish()
	if err == nil || value == nil || *value != 42 || len(collector.streams[0].data) > maxCoverageLine {
		t.Fatalf("bounded coverage: %v %v", value, err)
	}
}

func TestCoverageUsesLastMatchFirstNumberAndSeparateStreamOrdering(t *testing.T) {
	out, collector := coverageOutput(`coverage [^\n]+`, JobOutput{Stdout: io.Discard, Stderr: io.Discard})
	_, _ = io.WriteString(out.Stdout, "coverage 10% of 20 files\ncoverage 30% of 40")
	_, _ = io.WriteString(out.Stderr, "coverage 50% of 60\n")
	value, err := collector.finish()
	if err != nil || value == nil || *value != 50 {
		t.Fatalf("first numeric fragment and stream order = %v %v", value, err)
	}
	out, collector = coverageOutput(`coverage [0-9.]+%`, JobOutput{Stdout: io.Discard, Stderr: io.Discard})
	_, _ = io.WriteString(out.Stdout, "coverage ")
	_, _ = io.WriteString(out.Stderr, "90%\n")
	value, err = collector.finish()
	if err != nil || value != nil {
		t.Fatalf("combined unrelated stream fragments = %v %v", value, err)
	}
	out, collector = coverageOutput(`coverage [0-9]+%`, JobOutput{Stdout: io.Discard, Stderr: io.Discard})
	_, _ = io.WriteString(out.Stdout, "coverage 10% ; coverage 20%\n")
	value, err = collector.finish()
	if err != nil || value == nil || *value != 20 {
		t.Fatalf("last regex match = %v %v", value, err)
	}
}

func TestChildTreeDoesNotMultiplyRootConcurrency(t *testing.T) {
	var active, maxActive atomic.Int32
	backend := extensionBackend{execute: func(ctx context.Context, _ JobInvocation, _ JobOutput) (JobResult, error) {
		count := active.Add(1)
		for old := maxActive.Load(); count > old && !maxActive.CompareAndSwap(old, count); old = maxActive.Load() {
		}
		defer active.Add(-1)
		select {
		case <-ctx.Done():
			return JobResult{}, ctx.Err()
		case <-time.After(10 * time.Millisecond):
			return JobResult{}, nil
		}
	}}
	runner := extensionEngine(t, backend, Options{})
	child := newWorkflow(t, workflow.Job{ID: "one", Action: workflow.Command{Path: "one"}}, workflow.Job{ID: "two", Action: workflow.Command{Path: "two"}})
	parent := newWorkflow(t, workflow.Job{ID: "a", Trigger: &workflow.Trigger{Workflow: &child}}, workflow.Job{ID: "b", Trigger: &workflow.Trigger{Workflow: &child}})
	resolved := plan(t, runner, parent)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := runner.Run(ctx, resolved, RunOptions{Concurrency: 2})
	if err != nil || result.Outcome != OutcomeSuccess || maxActive.Load() != 2 {
		t.Fatalf("root concurrency multiplied: %#v %v max=%d", result, err, maxActive.Load())
	}
}

type sourcePreparerFunc func(context.Context, JobInvocation, JobOutput) error

func (prepare sourcePreparerFunc) PrepareSources(ctx context.Context, invocation JobInvocation, output JobOutput) error {
	return prepare(ctx, invocation, output)
}

type lifecycleWorkspace struct{ order *[]string }

func (lifecycleWorkspace) Finish(context.Context, string) error { return nil }

func (provider lifecycleWorkspace) Prepare(context.Context, JobIdentity) (Workspace, error) {
	*provider.order = append(*provider.order, "workspace")
	return lifecycleRoot(provider), nil
}

type lifecycleRoot struct{ order *[]string }

func (lifecycleRoot) Path() string { return "/attempt" }
func (root lifecycleRoot) Release(context.Context, bool) (bool, error) {
	*root.order = append(*root.order, "release")
	return false, nil
}

func TestSourceHooksRequireRealPreparerAndRunBeforeSources(t *testing.T) {
	var order []string
	backend := extensionBackend{execute: func(_ context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
		order = append(order, invocation.Job.Action.Path)
		return JobResult{}, nil
	}}
	graph := newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Path: "execute"}, Hooks: &workflow.Hooks{PreGetSources: []workflow.Command{{Path: "hook"}}}})
	runner := extensionEngine(t, backend, Options{})
	result, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
	if err != nil || result.Plan != nil {
		t.Fatalf("hooks accepted without source lifecycle: %#v %v", result, err)
	}
	runner = extensionEngine(t, backend, Options{Workspaces: lifecycleWorkspace{&order}, Sources: sourcePreparerFunc(func(_ context.Context, invocation JobInvocation, _ JobOutput) error {
		if invocation.Workspace != "/attempt" {
			return fmt.Errorf("wrong workspace %q", invocation.Workspace)
		}
		order = append(order, "sources")
		return nil
	})})
	executed, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
	if err != nil || executed.Outcome != OutcomeSuccess || !reflect.DeepEqual(order, []string{"workspace", "hook", "sources", "execute", "release"}) {
		t.Fatalf("source order %v: %#v %v", order, executed, err)
	}
}

func TestHookAndStepOutputSecretsAreRedactedBeforeCoverage(t *testing.T) {
	var order []string
	var output, diagnostics bytes.Buffer
	backend := extensionBackend{execute: func(_ context.Context, invocation JobInvocation, out JobOutput) (JobResult, error) {
		if invocation.Job.Action.Image != "base" || !reflect.DeepEqual(invocation.Job.Action.ImageEntrypoint, []string{""}) {
			t.Errorf("hook/step did not inherit image: %#v", invocation.Job.Action)
		}
		raw := invocation.Secrets["TOKEN"].Reveal()
		if len(raw) == 0 {
			return JobResult{}, errors.New("approved hook/step secret missing")
		}
		for _, part := range [][]byte{raw[:3], raw[3:], []byte("\n")} {
			if _, err := out.Stdout.Write(part); err != nil {
				return JobResult{}, err
			}
		}
		order = append(order, invocation.Job.Action.Path)
		return JobResult{}, nil
	}}
	runner := extensionEngine(t, backend, Options{
		Secrets: &testSecrets{}, Workspaces: lifecycleWorkspace{&order},
		Sources: sourcePreparerFunc(func(context.Context, JobInvocation, JobOutput) error { return nil }),
		Output: func(context.Context, JobIdentity) (JobOutput, error) {
			return JobOutput{Stdout: &output, Preview: &diagnostics}, nil
		},
	})
	graph := newWorkflow(t, workflow.Job{ID: "private", Action: workflow.Command{Image: "base", ImageEntrypoint: []string{""}}, Steps: []workflow.Step{{Command: workflow.Command{Path: "step"}}},
		Secrets: map[string]string{"binding": "TOKEN"}, Hooks: &workflow.Hooks{PreGetSources: []workflow.Command{{Path: "hook"}}}, Coverage: `credential-[0-9]+`})
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake", SecretGrants: []SecretGrant{{JobID: "private", Binding: "binding", Ref: secret.Ref{Scope: "default", Name: "token"}}}})
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan %#v %v", planned, err)
	}
	result, err := runner.Run(context.Background(), planned.Plan, RunOptions{})
	if err != nil || result.Outcome != OutcomeSuccess || result.Jobs[0].Coverage != nil || strings.Contains(output.String(), "credential") ||
		strings.Count(output.String(), "[REDACTED]") != 2 || diagnostics.String() != "$ hook\n$ step\n" ||
		!reflect.DeepEqual(order, []string{"workspace", "hook", "step", "release"}) {
		t.Fatalf("secret hook/step pipeline: %#v %v output=%q diagnostics=%q order=%v", result, err, output.String(), diagnostics.String(), order)
	}
}

func TestEnvironmentProviderLifecycleAndUnavailableTimers(t *testing.T) {
	provider := NewLocalDeployments()
	runner := extensionEngine(t, &fakeBackend{}, Options{Deployments: provider})
	graph := newWorkflow(t, workflow.Job{ID: "deploy", Action: workflow.Command{Path: "deploy"}, Environment: &workflow.Environment{Name: "review", Action: "start", URL: "http://localhost"}})
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
	records := provider.Records()
	if err != nil || result.Outcome != OutcomeSuccess || len(records) != 1 || !records[0].Finished || records[0].Deployment.Identity.RunID != result.ID || result.Jobs[0].Environment.Name != "review" {
		t.Fatalf("deployment %#v: %#v %v", records, result, err)
	}
	job := workflow.Job{ID: "auto-stop", Action: workflow.Command{Path: "run"}, Environment: &workflow.Environment{Name: "review", AutoStopIn: time.Hour}}
	rejected, err := runner.Plan(context.Background(), PlanRequest{Workflow: newWorkflow(t, job), Backend: "fake"})
	if err != nil || rejected.Plan != nil || !hasErrors(rejected.Diagnostics) {
		t.Fatalf("unavailable operation accepted %#v %v", rejected, err)
	}
}

func TestUnavailableCapabilityBlocksOnlyItsJob(t *testing.T) {
	child := newWorkflow(t, workflow.Job{ID: "child", Action: workflow.Command{Path: "run"}})
	graph := newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}},
		workflow.Job{ID: "release", Action: workflow.Command{Path: "release"}, Requirements: []string{"release", "identity"}},
		workflow.Job{ID: "announce", Action: workflow.Command{Path: "announce"}, Dependencies: []workflow.Dependency{{JobID: "release", Condition: workflow.OnSuccess}}},
		workflow.Job{ID: "trigger", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}, Requirements: []string{"identity"}},
		workflow.Job{ID: "status", PipelineStatus: &workflow.PipelineStatus{Project: "group/project"}, Requirements: []string{"identity"}},
		workflow.Job{ID: "unreached", Action: workflow.Command{Path: "unreached"}, Requirements: []string{"identity"},
			Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnFailure}}},
	)
	for name, runners := range map[string]map[string]RunnerProfile{
		"backend": nil,
		"runners": {"any": {Backend: "fake", Concurrency: 1, RunUntagged: true}},
	} {
		t.Run(name, func(t *testing.T) {
			backend := &fakeBackend{}
			runner := extensionEngine(t, backend, Options{Runners: runners, PipelineStatuses: pipelineStatusFunc(func(context.Context, workflow.PipelineStatus) (JobStatus, error) {
				t.Error("blocked status job queried its pipeline")
				return StatusSuccess, nil
			})})
			planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
			if err != nil || planned.Plan == nil {
				t.Fatalf("unavailable capability prevented planning: %#v %v", planned, err)
			}
			var warnings []string
			for _, item := range planned.Diagnostics {
				if item.Code == "plan.capability.unavailable" && item.Severity == workflow.SeverityWarning {
					warnings = append(warnings, item.JobID+": "+item.Message)
				}
			}
			if want := []string{
				"release: unavailable execution capability: release", "release: unavailable execution capability: identity",
				"trigger: unavailable execution capability: identity", "status: unavailable execution capability: identity",
				"unreached: unavailable execution capability: identity",
			}; !reflect.DeepEqual(warnings, want) {
				t.Fatalf("warnings = %q, want %q", warnings, want)
			}

			result, err := runner.Run(context.Background(), planned.Plan, RunOptions{})
			if err != nil || result.Outcome != OutcomeIncomplete || len(result.Children) != 0 || !reflect.DeepEqual(backend.executions, []string{"build"}) {
				t.Fatalf("run = %#v, %v; executions = %v", result, err, backend.executions)
			}
			statuses := make(map[string]JobStatus)
			for _, job := range result.Jobs {
				statuses[job.JobID] = job.Status
				if job.JobID == "release" && job.BlockedReason != "unavailable execution capability: release, identity" {
					t.Errorf("blocked reason = %q", job.BlockedReason)
				}
			}
			if want := map[string]JobStatus{
				"build": StatusSuccess, "release": StatusBlocked, "announce": StatusSkipped,
				"trigger": StatusBlocked, "status": StatusBlocked, "unreached": StatusSkipped,
			}; !reflect.DeepEqual(statuses, want) {
				t.Fatalf("statuses = %v, want %v", statuses, want)
			}
		})
	}
}

func TestUnavailableCapabilityBlocksOptionalManualJobOnlyWhenApproved(t *testing.T) {
	graph := newWorkflow(t,
		workflow.Job{ID: "release", Action: workflow.Command{Path: "release"}, Manual: true, AllowFailure: true, Requirements: []string{"release"}},
		workflow.Job{ID: "next", Action: workflow.Command{Path: "next"}, Dependencies: []workflow.Dependency{{JobID: "release", Condition: workflow.OnSuccessOrSkipped}}},
	)
	for _, test := range []struct {
		approved      []string
		outcome       RunOutcome
		release, next JobStatus
	}{
		{outcome: OutcomeSuccess, release: StatusManual, next: StatusSuccess},
		{approved: []string{"release"}, outcome: OutcomeIncomplete, release: StatusBlocked, next: StatusSkipped},
	} {
		runner := newTestEngine(t, &fakeBackend{})
		result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{ApprovedManualJobs: test.approved})
		if err != nil || result.Outcome != test.outcome || result.Jobs[0].Status != test.release || result.Jobs[1].Status != test.next {
			t.Errorf("approved %v: %#v, %v", test.approved, result, err)
		}
	}
}

func TestUnavailableCapabilityKeepsConfigurationErrors(t *testing.T) {
	backend := &fakeBackend{checkResult: []workflow.Diagnostic{errorDiagnostic("test.unsupported", "unsupported command", "")}}
	runner := extensionEngine(t, backend, Options{})
	planned, err := runner.Plan(context.Background(), PlanRequest{Backend: "fake", Workflow: newWorkflow(t,
		workflow.Job{ID: "release", Action: workflow.Command{Path: "release"}, Requirements: []string{"release"}},
	)})
	if err != nil || planned.Plan != nil || !hasErrors(planned.Diagnostics) {
		t.Fatalf("backend configuration error was accepted: %#v %v", planned, err)
	}
}

func TestPlanEnvironmentStopKeepsSkippedPrerequisites(t *testing.T) {
	ctx := context.Background()
	runner := extensionEngine(t, &fakeBackend{}, Options{Deployments: NewLocalDeployments()})
	graph := newWorkflow(t,
		workflow.Job{ID: "notify", Action: workflow.Command{Path: "notify"}, SkipReason: "never runs"},
		workflow.Job{ID: "deploy", Action: workflow.Command{Path: "deploy"},
			Dependencies: []workflow.Dependency{{JobID: "notify", Condition: workflow.OnSuccessOrSkipped}},
			Environment:  &workflow.Environment{Name: "review", OnStop: "cleanup"}},
		workflow.Job{ID: "cleanup", Action: workflow.Command{Path: "cleanup"}, Manual: true, AllowFailure: true,
			Dependencies: []workflow.Dependency{{JobID: "notify", Condition: workflow.OnSuccessOrSkipped}},
			Environment:  &workflow.Environment{Name: "review", Action: "stop"}},
	)
	planned := plan(t, runner, graph)
	source, err := runner.Run(ctx, planned, RunOptions{})
	if err != nil || source.Outcome != OutcomeSuccess {
		t.Fatalf("deployment outcome = %q, error = %v", source.Outcome, err)
	}
	stop, err := planned.PlanEnvironmentStop("review", source)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(ctx, stop.Plan, stop.Options)
	if err != nil {
		t.Fatal(err)
	}
	statuses := make(map[string]JobStatus, len(result.Jobs))
	for _, job := range result.Jobs {
		statuses[job.JobID] = job.Status
	}
	if result.Outcome != OutcomeSuccess || statuses["notify"] != StatusSkipped ||
		statuses["deploy"] != StatusReused || statuses["cleanup"] != StatusSuccess {
		t.Fatalf("stop result = %#v", result)
	}
}

func TestPlanEnvironmentStopRejectsSkippedNeeds(t *testing.T) {
	runner := extensionEngine(t, &fakeBackend{}, Options{Deployments: NewLocalDeployments()})
	planned := plan(t, runner, newWorkflow(t,
		workflow.Job{ID: "notify", Action: workflow.Command{Path: "notify"}, SkipReason: "never runs"},
		workflow.Job{ID: "deploy", Action: workflow.Command{Path: "deploy"}, Environment: &workflow.Environment{Name: "review", OnStop: "cleanup"}},
		workflow.Job{ID: "cleanup", Action: workflow.Command{Path: "cleanup"}, Manual: true, AllowFailure: true,
			Dependencies: []workflow.Dependency{{JobID: "notify", Condition: workflow.OnSuccess}},
			Environment:  &workflow.Environment{Name: "review", Action: "stop"}},
	))
	source, err := runner.Run(context.Background(), planned, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := planned.PlanEnvironmentStop("review", source); err == nil || !strings.Contains(err.Error(), `prerequisite "notify" was skipped`) {
		t.Fatalf("stop job with a skipped need was accepted: %v", err)
	}
}

func TestPlanEnvironmentStopChecksSourceEnvironmentMetadata(t *testing.T) {
	ctx := context.Background()
	runner := extensionEngine(t, &fakeBackend{}, Options{Deployments: NewLocalDeployments()})
	graph := newWorkflow(t,
		workflow.Job{ID: "deploy", Action: workflow.Command{Path: "deploy"},
			Environment: &workflow.Environment{Name: "review", OnStop: "cleanup", DeploymentTier: "canary"}},
		workflow.Job{ID: "cleanup", Action: workflow.Command{Path: "cleanup"}, Manual: true, AllowFailure: true,
			Dependencies: []workflow.Dependency{{JobID: "deploy", Condition: workflow.OnSuccess}},
			Environment:  &workflow.Environment{Name: "review", Action: "stop"}},
	)
	planned := plan(t, runner, graph)
	source, err := runner.Run(ctx, planned, RunOptions{})
	if err != nil || source.Outcome != OutcomeSuccess {
		t.Fatalf("deployment outcome = %q, error = %v", source.Outcome, err)
	}
	if _, err := planned.PlanEnvironmentStop("review", source); err != nil {
		t.Fatalf("matching deployment result: %v", err)
	}

	source.Jobs[0].Environment.DeploymentTier = "different"
	if tier := planned.Jobs()[0].Job().Environment.DeploymentTier; tier != "canary" {
		t.Fatalf("modifying result changed planned deployment tier to %q", tier)
	}
	if _, err := planned.PlanEnvironmentStop("review", source); err == nil || !strings.Contains(err.Error(), `environment metadata for deployment job "deploy"`) {
		t.Fatalf("mismatched deployment error = %v", err)
	}

	source.Jobs[0].Environment.DeploymentTier = "canary"
	source.Jobs[1].Environment = nil
	if _, err := planned.PlanEnvironmentStop("review", source); err == nil || !strings.Contains(err.Error(), `environment metadata for stop job "cleanup"`) {
		t.Fatalf("missing stop metadata error = %v", err)
	}
}
