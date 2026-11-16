package engine

import (
	"context"
	"testing"

	"github.com/azinke/nodra/pkg/workflow"
)

func TestPlanRejectsArtifactExecutionUntilSafeBackendExists(t *testing.T) {
	backend := &fakeBackend{}
	runner := newTestEngine(t, backend)
	graph := newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}, Artifacts: &workflow.ArtifactSpec{Paths: []string{"out/file"}}})
	result, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
	if err != nil || result.Plan != nil || len(result.Diagnostics) == 0 || result.Diagnostics[0].Code != "plan.artifact.unsupported" {
		t.Fatalf("plan = %#v, %v", result, err)
	}
	if len(backend.executions) != 0 {
		t.Fatal("backend executed an unsupported artifact job")
	}
}
