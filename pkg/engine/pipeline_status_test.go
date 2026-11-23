package engine

import (
	"context"
	"testing"

	"github.com/azinke/nodra/pkg/workflow"
)

type pipelineStatusFunc func(context.Context, workflow.PipelineStatus) (JobStatus, error)

func (resolve pipelineStatusFunc) ResolvePipelineStatus(ctx context.Context, source workflow.PipelineStatus) (JobStatus, error) {
	return resolve(ctx, source)
}

func TestPipelineStatusJobUsesProviderWithoutBackend(t *testing.T) {
	for _, status := range []JobStatus{StatusSuccess, StatusFailed, StatusCanceled, StatusSkipped, StatusManual} {
		t.Run(string(status), func(t *testing.T) {
			calls := 0
			source := workflow.PipelineStatus{Project: "opaque-project"}
			provider := pipelineStatusFunc(func(_ context.Context, got workflow.PipelineStatus) (JobStatus, error) {
				calls++
				if got != source {
					t.Fatalf("project = %#v; want %#v", got, source)
				}
				return status, nil
			})
			options := Options{PipelineStatuses: provider}
			model := newWorkflow(t, workflow.Job{ID: "mirror", PipelineStatus: &source})
			runner, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			planned, err := runner.Plan(t.Context(), PlanRequest{Workflow: model})
			if err != nil || planned.Plan == nil || len(planned.Diagnostics) != 0 || calls != 0 {
				t.Fatalf("plan = %#v, err = %v, calls = %d", planned, err, calls)
			}
			if job := NewPlanSnapshot(planned.Plan).Jobs[0]; job.PipelineStatus == nil || *job.PipelineStatus != source || job.Backend != "" {
				t.Fatalf("unexpected planned status job %#v", job)
			}
			result, err := runner.Run(t.Context(), planned.Plan, RunOptions{})
			if err != nil || calls != 1 || len(result.Jobs) != 1 || result.Jobs[0].Status != status {
				t.Fatalf("run = %#v, err = %v, calls = %d", result, err, calls)
			}
			options.PipelineStatuses = nil
			options.Backends = map[string]Backend{"unused": scriptBackend{}}
			unconfigured, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			resultPlan, err := unconfigured.Plan(t.Context(), PlanRequest{Workflow: model})
			if err != nil || resultPlan.Plan != nil || len(resultPlan.Diagnostics) != 1 ||
				resultPlan.Diagnostics[0].Code != "plan.pipeline_status.provider" {
				t.Fatalf("unconfigured plan = %#v, err = %v", resultPlan, err)
			}
		})
	}
}
