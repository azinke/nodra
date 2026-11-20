package engine

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/azinke/nodra/pkg/workflow"
)

// pagesFiles is a memoryFiles that records Pages deployments.
type pagesFiles struct {
	*memoryFiles
	mu       sync.Mutex
	deployed []workflow.Pages
	err      error
}

func (files *pagesFiles) PublishPages(_ context.Context, _ JobIdentity, spec workflow.Pages) error {
	files.mu.Lock()
	defer files.mu.Unlock()
	if files.err != nil {
		return files.err
	}
	files.deployed = append(files.deployed, spec)
	return nil
}

func pagesJob(script string) workflow.Job {
	return workflow.Job{ID: "pages", Action: workflow.Command{Path: script},
		Artifacts: &workflow.ArtifactSpec{Paths: []string{"public"}}, Pages: &workflow.Pages{Publish: "public"}}
}

func TestRunDeploysPagesOnlyAfterCleanSuccess(t *testing.T) {
	for _, test := range []struct {
		name      string
		exitCode  int
		write     bool
		err       error
		deployed  bool
		status    JobStatus
		failureOK bool
	}{
		{name: "success", write: true, deployed: true, status: StatusSuccess},
		{name: "script failure", exitCode: 1, write: true, status: StatusFailed},
		{name: "no artifacts", status: StatusFailed, failureOK: true},
		{name: "deploy error", write: true, err: errors.New("disk full"), status: StatusFailed, failureOK: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
				"pages": func(root string, _ int) (int, error) {
					if test.write {
						writeFile(t, root, "public/index.html", "site")
					}
					return test.exitCode, nil
				},
			}}
			files := &pagesFiles{memoryFiles: newMemoryFiles(), err: test.err}
			runner, err := New(Options{Backends: map[string]Backend{"fake": backend}, Workspaces: newFakeWorkspaces(t), Files: files, Pages: true})
			if err != nil {
				t.Fatal(err)
			}
			result := runTransfer(t, runner, newWorkflow(t, pagesJob("pages")))
			job := result.Jobs[0]
			if job.Status != test.status || (len(files.deployed) == 1) != test.deployed {
				t.Fatalf("status=%s deployed=%v", job.Status, files.deployed)
			}
			if test.failureOK && job.Attempts[len(job.Attempts)-1].FailureKind != workflow.FailureRunnerSystem {
				t.Fatalf("deployment failure kind = %#v", job.Attempts)
			}
		})
	}
}

func TestRunPagesWithoutDeployment(t *testing.T) {
	for _, test := range []struct {
		name      string
		write     bool
		publisher bool
	}{
		{name: "publisher is not called", write: true, publisher: true},
		{name: "publisher is not required", write: true},
		{name: "missing site is not an error"},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
				"pages": func(root string, _ int) (int, error) {
					if test.write {
						writeFile(t, root, "public/index.html", "site")
					}
					return 0, nil
				},
			}}
			files := newMemoryFiles()
			var store FileStore = files
			if test.publisher {
				store = &pagesFiles{memoryFiles: files, err: errors.New("Pages publisher must not be called")}
			}
			runner, err := New(Options{Backends: map[string]Backend{"fake": backend}, Workspaces: newFakeWorkspaces(t), Files: store})
			if err != nil {
				t.Fatal(err)
			}
			planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: newWorkflow(t, pagesJob("pages")), Backend: "fake"})
			if err != nil || planned.Plan == nil || !slices.ContainsFunc(planned.Diagnostics, func(item workflow.Diagnostic) bool {
				return item.Code == "plan.pages.disabled" && item.Severity == workflow.SeverityWarning && item.JobID == "pages"
			}) {
				t.Fatalf("plan=%v diagnostics=%#v err=%v", planned.Plan != nil, planned.Diagnostics, err)
			}
			result, err := runner.Run(context.Background(), planned.Plan, RunOptions{})
			if err != nil || result.Outcome != OutcomeSuccess || len(result.Jobs) != 1 || result.Jobs[0].Status != StatusSuccess {
				t.Fatalf("run=%#v err=%v", result, err)
			}
			stored := files.artifacts[JobIdentity{RunID: result.ID, JobID: "pages", Attempt: 1}]
			if test.write && string(stored["public/index.html"]) != "site" || !test.write && len(stored) != 0 {
				t.Fatalf("artifacts = %#v", stored)
			}
		})
	}

	t.Run("shared workspace", func(t *testing.T) {
		backend := &fakeBackend{}
		runner, err := New(Options{Backends: map[string]Backend{"fake": backend}})
		if err != nil {
			t.Fatal(err)
		}
		result := runTransfer(t, runner, newWorkflow(t, pagesJob("pages")))
		if result.Outcome != OutcomeSuccess || len(result.Jobs) != 1 || result.Jobs[0].Status != StatusSuccess ||
			!slices.Equal(backend.executions, []string{"pages"}) {
			t.Fatalf("run=%#v executions=%v", result, backend.executions)
		}
	})
}

func TestRunRechecksPagesDeploymentOption(t *testing.T) {
	graph := newWorkflow(t, pagesJob("pages"))
	backend := &fakeBackend{}
	planner, err := New(Options{Backends: map[string]Backend{"fake": backend}})
	if err != nil {
		t.Fatal(err)
	}
	planned := plan(t, planner, graph)
	runner, err := New(Options{Backends: map[string]Backend{"fake": backend}, Pages: true})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(context.Background(), planned, RunOptions{})
	if err != nil || result.Outcome != OutcomeFailed || len(backend.executions) != 0 ||
		!slices.ContainsFunc(result.Diagnostics, func(item workflow.Diagnostic) bool {
			return item.Code == "plan.pages.isolation" && item.Severity == workflow.SeverityError
		}) {
		t.Fatalf("run=%#v executions=%v err=%v", result, backend.executions, err)
	}
}

func TestPlanRejectsPagesThatCannotDeploy(t *testing.T) {
	graph := newWorkflow(t, pagesJob("pages"))
	runner, err := New(Options{Backends: map[string]Backend{"fake": &fakeBackend{}}, Pages: true})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
	if err != nil || planned.Plan != nil || !slices.ContainsFunc(planned.Diagnostics, func(item workflow.Diagnostic) bool {
		return item.Code == "plan.pages.isolation" && item.Severity == workflow.SeverityError
	}) {
		t.Fatalf("plan=%v diagnostics=%#v err=%v", planned.Plan != nil, planned.Diagnostics, err)
	}
	runner, err = New(Options{Backends: map[string]Backend{"fake": scriptBackend{}}, Workspaces: newFakeWorkspaces(t), Files: newMemoryFiles(), Pages: true})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
	if err != nil || result.Outcome != OutcomeFailed || len(result.Diagnostics) == 0 || result.Diagnostics[0].Code != "run.pages.store" {
		t.Fatalf("store without Pages support: %#v %v", result.Diagnostics, err)
	}
}
