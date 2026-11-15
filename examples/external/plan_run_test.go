package external_test

import (
	"context"
	"errors"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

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
