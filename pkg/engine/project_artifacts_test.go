package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/azinke/nodra/pkg/workflow"
)

type projectArtifactRestoreFunc func(context.Context, workflow.ProjectArtifact, string) error

func (restore projectArtifactRestoreFunc) RestoreProjectArtifacts(ctx context.Context, source workflow.ProjectArtifact, root string) error {
	return restore(ctx, source, root)
}

type projectArtifactVariables map[string]string

func (variables projectArtifactVariables) RestoreProjectArtifacts(context.Context, workflow.ProjectArtifact, string) error {
	return errors.New("variables-capable restore was not selected")
}

func (variables projectArtifactVariables) RestoreProjectArtifactsWithVariables(context.Context, workflow.ProjectArtifact, string) (map[string]string, error) {
	return variables, nil
}

func TestProjectArtifactVariablesRespectLocalAndSuppliedPrecedence(t *testing.T) {
	flow := newWorkflow(t,
		workflow.Job{ID: "produce", Action: workflow.Command{Path: "produce"},
			Artifacts: &workflow.ArtifactSpec{DotenvReports: []string{"local.env"}}},
		workflow.Job{ID: "consume", Action: workflow.Command{Path: "consume", Env: map[string]string{"SUPPLIED": "pipeline", "VERSION": "job"}},
			Dependencies: []workflow.Dependency{{JobID: "produce", Condition: workflow.OnSuccess}},
			Artifacts: &workflow.ArtifactSpec{
				Projects:  []workflow.ProjectArtifact{{Project: "42", Ref: "main", JobID: "build"}},
				Producers: []string{"produce"}, DotenvInputs: []string{"local.env"}, DotenvProtected: []string{"SUPPLIED"},
			}},
	)
	backend := scriptBackend{
		scripts: map[string]func(string, int) (int, error){
			"produce": func(root string, _ int) (int, error) {
				writeFile(t, root, "local.env", "VERSION=local\nSUPPLIED=local\n")
				return 0, nil
			},
		},
		checkInvocation: func(invocation JobInvocation) error {
			if invocation.Job.ID != "consume" {
				return nil
			}
			env := invocation.Job.Action.Env
			if env["VERSION"] != "local" || env["SUPPLIED"] != "pipeline" || env["ORIGIN"] != "remote" {
				return fmt.Errorf("unexpected consumer environment %v", env)
			}
			return nil
		},
	}
	variables := projectArtifactVariables{"VERSION": "remote", "SUPPLIED": "remote", "ORIGIN": "remote"}
	runner, err := New(Options{
		Backends: map[string]Backend{"fake": backend}, Workspaces: newFakeWorkspaces(t), Files: newMemoryFiles(),
		ProjectArtifacts: variables,
	})
	if err != nil {
		t.Fatal(err)
	}
	result := runTransfer(t, runner, flow)
	if result.Outcome != OutcomeSuccess || variables["VERSION"] != "remote" {
		t.Fatalf("outcome = %s, variables = %v: %#v", result.Outcome, variables, result.Jobs)
	}
}

func TestProjectArtifactRestoredBeforeJobAndRetriedOnFailure(t *testing.T) {
	source := workflow.ProjectArtifact{Project: "42", Ref: "main", JobID: "produce"}
	flow := newWorkflow(t, workflow.Job{
		ID: "consume", Action: workflow.Command{Path: "consume"},
		Artifacts: &workflow.ArtifactSpec{Projects: []workflow.ProjectArtifact{source}},
		Retries:   1, RetryPolicy: &workflow.RetryPolicy{When: []workflow.FailureKind{workflow.FailureRunnerSystem}},
	})
	var restores, executions int
	backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
		"consume": func(root string, attempt int) (int, error) {
			executions++
			value, err := os.ReadFile(filepath.Join(root, "produced"))
			if attempt != 2 || err != nil || string(value) != "project artifact" {
				return 1, fmt.Errorf("attempt %d got artifact %q: %v", attempt, value, err)
			}
			return 0, nil
		},
	}}
	options := Options{Backends: map[string]Backend{"fake": backend}, Workspaces: newFakeWorkspaces(t)}
	runner, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	withoutProvider, err := runner.Plan(t.Context(), PlanRequest{Workflow: flow, Backend: "fake"})
	if err != nil || !slices.ContainsFunc(withoutProvider.Diagnostics, func(item workflow.Diagnostic) bool {
		return item.Code == "plan.artifact.project.provider"
	}) {
		t.Fatalf("plan without artifact importer = %#v, %v", withoutProvider, err)
	}
	options.ProjectArtifacts = projectArtifactRestoreFunc(func(_ context.Context, reference workflow.ProjectArtifact, root string) error {
		restores++
		if reference != source || restores == 1 {
			return errors.New("cannot restore project artifact")
		}
		return os.WriteFile(filepath.Join(root, "produced"), []byte("project artifact"), 0o600)
	})
	runner, err = New(options)
	if err != nil {
		t.Fatal(err)
	}
	planned := plan(t, runner, flow)
	if restores != 0 {
		t.Fatal("planning restored artifacts")
	}
	result, err := runner.Run(t.Context(), planned, RunOptions{})
	if err != nil || len(result.Jobs) != 1 || result.Jobs[0].Status != StatusSuccess || restores != 2 || executions != 1 {
		t.Fatalf("result=%#v err=%v restores=%d executions=%d", result, err, restores, executions)
	}
}

func TestPlanChecksProjectArtifactsForJobsWithoutMatchingRunners(t *testing.T) {
	flow := newWorkflow(t, workflow.Job{
		ID: "consume", Action: workflow.Command{Path: "consume"}, Tags: []string{"unmatched"},
		Artifacts: &workflow.ArtifactSpec{Projects: []workflow.ProjectArtifact{{Project: "42", Ref: "main", JobID: "produce"}}},
	})
	runner, err := New(Options{Backends: map[string]Backend{"fake": scriptBackend{}}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Plan(t.Context(), PlanRequest{Workflow: flow, Backend: "fake"})
	if err != nil || result.Plan != nil || !slices.ContainsFunc(result.Diagnostics, func(item workflow.Diagnostic) bool {
		return item.Code == "plan.artifact.project.isolation"
	}) {
		t.Fatalf("plan with no runner and shared workspaces = %#v, %v", result, err)
	}
}
