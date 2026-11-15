package external_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/azinke/nodra/pkg/backend/local"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestExternalLocalBackendWithoutCLIOrFrontend(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	backend, err := local.New(local.Options{Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	graph, err := workflow.New([]workflow.Job{{
		ID: "local",
		Action: workflow.Command{Path: executable, Args: []string{"-test.run=^TestExternalProcessHelper$"},
			Env: map[string]string{"MESSAGE": "standalone", "NODRA_EXTERNAL_HELPER": "1", "GORACE": "atexit_sleep_ms=0"}},
	}})
	if err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	runner, err := engine.New(engine.Options{
		Backends: map[string]engine.Backend{"local": backend},
		Output: func(context.Context, engine.JobIdentity) (engine.JobOutput, error) {
			return engine.JobOutput{Stdout: &output}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), engine.PlanRequest{Workflow: graph, Backend: "local"})
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan: %#v %v", planned, err)
	}
	result, err := runner.Run(context.Background(), planned.Plan, engine.RunOptions{})
	if err != nil || result.Outcome != engine.OutcomeSuccess || output.String() != "standalone" {
		t.Fatalf("local execution: %#v output=%q err=%v", result, output.String(), err)
	}
}

func TestExternalProcessHelper(t *testing.T) {
	if os.Getenv("NODRA_EXTERNAL_HELPER") != "1" {
		return
	}
	if _, err := fmt.Fprint(os.Stdout, os.Getenv("MESSAGE")); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

type fakeBackend struct{}

func (fakeBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (fakeBackend) Execute(_ context.Context, invocation engine.JobInvocation, _ engine.JobOutput) (engine.JobResult, error) {
	if invocation.Job.Action.Path != "echo" || invocation.Attempt != 1 {
		return engine.JobResult{}, errors.New("unexpected invocation")
	}
	return engine.JobResult{}, nil
}

func TestExternalGoApplicationCanPlanAndRun(t *testing.T) {
	graph, err := workflow.New([]workflow.Job{
		{ID: "build", Action: workflow.Command{Path: "echo", Args: []string{"build"}}},
		{
			ID:           "test",
			Action:       workflow.Command{Path: "echo", Args: []string{"test"}},
			Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := engine.New(engine.Options{Backends: map[string]engine.Backend{"fake": fakeBackend{}}})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), engine.PlanRequest{
		Workflow: graph,
		Jobs:     []string{"test"},
		Backend:  "fake",
	})
	if err != nil {
		t.Fatal(err)
	}
	if planned.Plan == nil || len(planned.Plan.Jobs()) != 2 {
		t.Fatalf("plan = %#v, want dependency closure", planned)
	}
	result, err := runner.Run(context.Background(), planned.Plan, engine.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != engine.OutcomeSuccess || len(result.Jobs) != 2 {
		t.Fatalf("run result = %#v, want successful two-job run", result)
	}
}
