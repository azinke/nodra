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

func TestPlanRejectsPagesThatCannotDeploy(t *testing.T) {
	graph := newWorkflow(t, pagesJob("pages"))
	for _, test := range []struct {
		name    string
		options Options
		code    string
	}{
		{"disabled", Options{Workspaces: newFakeWorkspaces(t), Files: &pagesFiles{memoryFiles: newMemoryFiles()}}, "plan.pages.disabled"},
		{"shared", Options{Pages: true}, "plan.pages.isolation"},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.options.Backends = map[string]Backend{"fake": &fakeBackend{}}
			runner, err := New(test.options)
			if err != nil {
				t.Fatal(err)
			}
			result, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
			codes := make([]string, 0, len(result.Diagnostics))
			for _, item := range result.Diagnostics {
				codes = append(codes, item.Code)
			}
			if err != nil || result.Plan != nil || !slices.Contains(codes, test.code) {
				t.Fatalf("plan=%v err=%v codes=%v", result.Plan != nil, err, codes)
			}
		})
	}
	runner, err := New(Options{Backends: map[string]Backend{"fake": scriptBackend{}}, Workspaces: newFakeWorkspaces(t), Files: newMemoryFiles(), Pages: true})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
	if err != nil || result.Outcome != OutcomeFailed || len(result.Diagnostics) == 0 || result.Diagnostics[0].Code != "run.pages.store" {
		t.Fatalf("store without Pages support: %#v %v", result.Diagnostics, err)
	}
}
