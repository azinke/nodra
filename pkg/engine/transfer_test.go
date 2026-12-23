package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/pathglob"
	"github.com/azinke/nodra/pkg/workflow"
)

// fakeWorkspaces gives every attempt a fresh directory and records releases.
type fakeWorkspaces struct {
	root     string
	mu       sync.Mutex
	prepared []string
	released map[string]bool
	finished []string
	// keepFailed keeps failed workspaces instead of removing them.
	keepFailed bool
}

func newFakeWorkspaces(t *testing.T) *fakeWorkspaces {
	return &fakeWorkspaces{root: t.TempDir(), released: make(map[string]bool)}
}

func (provider *fakeWorkspaces) Prepare(_ context.Context, identity JobIdentity) (Workspace, error) {
	path := filepath.Join(provider.root, fmt.Sprintf("%s-a%d", identity.JobID, identity.Attempt))
	if err := os.Mkdir(path, 0o700); err != nil {
		return nil, err
	}
	provider.mu.Lock()
	provider.prepared = append(provider.prepared, path)
	provider.mu.Unlock()
	return fakeWorkspace{provider: provider, path: path}, nil
}

func (provider *fakeWorkspaces) Finish(_ context.Context, runID string) error {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.finished = append(provider.finished, runID)
	return nil
}

type fakeWorkspace struct {
	provider *fakeWorkspaces
	path     string
}

type executionWorkspaceProvider struct {
	*fakeWorkspaces
	order  *[]string
	failAt int
}

func (provider executionWorkspaceProvider) Prepare(ctx context.Context, identity JobIdentity) (Workspace, error) {
	workspace, err := provider.fakeWorkspaces.Prepare(ctx, identity)
	if err != nil {
		return nil, err
	}
	return &executionWorkspace{Workspace: workspace, order: provider.order, failAt: provider.failAt}, nil
}

type executionWorkspace struct {
	Workspace
	order  *[]string
	failAt int
	count  int
}

func (workspace *executionWorkspace) PrepareExecution(context.Context) error {
	*workspace.order = append(*workspace.order, "permissions")
	workspace.count++
	if workspace.count == workspace.failAt {
		return errors.New("permission failure")
	}
	return nil
}

type recordingCache struct {
	*memoryFiles
	order *[]string
}

func (files recordingCache) RestoreCache(context.Context, string, string) (bool, error) {
	*files.order = append(*files.order, "cache")
	return false, nil
}

type permissionBackend struct {
	extensionBackend
	defaultImage bool
}

func (backend permissionBackend) NeedsWritableWorkspace(job workflow.Job) bool {
	return backend.defaultImage || job.Action.Image != ""
}

func (backend permissionBackend) UsesContainerWorkspace(job workflow.Job) bool {
	return backend.defaultImage || job.Action.Image != ""
}

func TestWorkspaceExecutionPreparationOrder(t *testing.T) {
	for _, failAt := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("failAt=%d", failAt), func(t *testing.T) {
			var order []string
			provider := executionWorkspaceProvider{fakeWorkspaces: newFakeWorkspaces(t), order: &order, failAt: failAt}
			transfer := fileTransfer{
				workspaces: provider,
				sources: sourcePreparerFunc(func(context.Context, JobInvocation, JobOutput) error {
					order = append(order, "sources")
					return nil
				}),
				files: recordingCache{memoryFiles: newMemoryFiles(), order: &order},
			}
			job := workflow.Job{
				ID: "job", Action: workflow.Command{Path: "execute", Image: "image"},
				Hooks:  &workflow.Hooks{PostGetSources: []workflow.Command{{Path: "post-sources"}}},
				Caches: []workflow.CacheSpec{{Key: "cache", Paths: []string{"cache"}, Policy: workflow.CachePull}},
			}
			backend := permissionBackend{extensionBackend: extensionBackend{execute: func(_ context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
				order = append(order, invocation.Job.Action.Path)
				return JobResult{}, nil
			}}}
			run := transfer.run(context.Background(), stepsBackend{Backend: backend}, JobInvocation{Job: job, Identity: JobIdentity{JobID: "job", Attempt: 1}}, JobOutput{}, nil, &redactions{})
			if failAt != 0 {
				want := []string{"sources", "permissions"}
				if failAt == 2 {
					want = append(want, "post-sources", "cache", "permissions")
				}
				if run.err == nil || !strings.Contains(run.err.Error(), "permission failure") || !slices.Equal(order, want) {
					t.Fatalf("failed preparation: order=%v, error=%v", order, run.err)
				}
			} else if run.err != nil || !slices.Equal(order, []string{"sources", "permissions", "post-sources", "cache", "permissions", "execute"}) {
				t.Fatalf("execution order=%v, error=%v", order, run.err)
			}
		})
	}
}

func TestWorkspacePreparationSelectsContainerCommands(t *testing.T) {
	for _, test := range []struct {
		name         string
		defaultImage bool
		job          workflow.Job
		want         []string
	}{
		{name: "local", job: workflow.Job{Action: workflow.Command{Path: "local"}}, want: []string{"sources", "local"}},
		{name: "default image", defaultImage: true, job: workflow.Job{Action: workflow.Command{Path: "container"}}, want: []string{"sources", "permissions", "container"}},
		{name: "container step", job: workflow.Job{Steps: []workflow.Step{{Command: workflow.Command{Path: "container", Image: "image"}}}}, want: []string{"sources", "permissions", "container"}},
		{name: "pre-source container", job: workflow.Job{Action: workflow.Command{Path: "local"}, Hooks: &workflow.Hooks{PreGetSources: []workflow.Command{{Path: "pre", Image: "image"}}}}, want: []string{"permissions", "pre", "sources", "local"}},
		{name: "post-source container", job: workflow.Job{Action: workflow.Command{Path: "local"}, Hooks: &workflow.Hooks{PostGetSources: []workflow.Command{{Path: "post", Image: "image"}}}}, want: []string{"sources", "permissions", "post", "local"}},
		{name: "build hook container", job: workflow.Job{Action: workflow.Command{Path: "local"}, Hooks: &workflow.Hooks{PreBuild: []workflow.Command{{Path: "build", Image: "image"}}}}, want: []string{"sources", "permissions", "build", "local"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var order []string
			transfer := fileTransfer{
				workspaces: executionWorkspaceProvider{fakeWorkspaces: newFakeWorkspaces(t), order: &order},
				sources: sourcePreparerFunc(func(_ context.Context, invocation JobInvocation, _ JobOutput) error {
					if want := test.name != "local"; invocation.ContainerWorkspace != want {
						t.Errorf("container workspace = %t, want %t", invocation.ContainerWorkspace, want)
					}
					order = append(order, "sources")
					return nil
				}),
			}
			backend := permissionBackend{defaultImage: test.defaultImage, extensionBackend: extensionBackend{execute: func(_ context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
				order = append(order, invocation.Job.Action.Path)
				return JobResult{}, nil
			}}}
			test.job.ID = "job"
			run := transfer.run(context.Background(), stepsBackend{Backend: backend}, JobInvocation{Job: test.job, Identity: JobIdentity{JobID: "job", Attempt: 1}}, JobOutput{}, nil, &redactions{})
			if run.err != nil || !slices.Equal(order, test.want) {
				t.Fatalf("order = %v, want %v; error: %v", order, test.want, run.err)
			}
		})
	}
}

func (workspace fakeWorkspace) Path() string { return workspace.path }

func (workspace fakeWorkspace) Release(_ context.Context, failed bool) (bool, error) {
	workspace.provider.mu.Lock()
	defer workspace.provider.mu.Unlock()
	workspace.provider.released[workspace.path] = failed
	if failed && workspace.provider.keepFailed {
		return true, nil
	}
	return false, os.RemoveAll(workspace.path)
}

// scriptBackend runs a Go function per job inside the attempt workspace.
type scriptBackend struct {
	scripts         map[string]func(workspace string, attempt int) (int, error)
	checkInvocation func(JobInvocation) error
}

func (backend scriptBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (backend scriptBackend) Execute(_ context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
	if invocation.Workspace == "" {
		return JobResult{}, errors.New("no attempt workspace")
	}
	if backend.checkInvocation != nil {
		if err := backend.checkInvocation(invocation); err != nil {
			return JobResult{}, err
		}
	}
	script := backend.scripts[invocation.Job.ID]
	if script == nil {
		return JobResult{}, nil
	}
	code, err := script(invocation.Workspace, invocation.Attempt)
	return JobResult{ExitCode: code}, err
}

// memoryFiles is an in-memory FileStore keeping file contents by name.
type memoryFiles struct {
	mu        sync.Mutex
	artifacts map[JobIdentity]map[string][]byte
	caches    map[string]map[string][]byte
}

func newMemoryFiles() *memoryFiles {
	return &memoryFiles{artifacts: make(map[JobIdentity]map[string][]byte), caches: make(map[string]map[string][]byte)}
}

func (files *memoryFiles) RestoreArtifacts(_ context.Context, producer JobIdentity, root string) error {
	files.mu.Lock()
	defer files.mu.Unlock()
	stored, ok := files.artifacts[producer]
	if !ok {
		return errors.New("no artifacts")
	}
	return writeTree(root, stored)
}

func (files *memoryFiles) PublishArtifacts(ctx context.Context, identity JobIdentity, spec workflow.ArtifactSpec, root string) (bool, error) {
	selected, err := readTree(ctx, root, spec.Paths, spec.Exclude)
	if err != nil || len(selected) == 0 {
		if err != nil {
			return false, err
		}
	}
	if len(spec.DotenvReports) > 0 {
		reports, err := readTree(ctx, root, spec.DotenvReports, nil)
		if err != nil {
			return false, err
		}
		for name, data := range reports {
			selected[name] = data
		}
	}
	reportsPublished := false
	for _, report := range spec.Reports {
		reports, err := readTree(ctx, root, report.Paths, nil)
		if err != nil {
			return false, err
		}
		reportsPublished = reportsPublished || len(reports) > 0
	}
	if len(selected) == 0 && !reportsPublished {
		return false, nil
	}
	files.mu.Lock()
	defer files.mu.Unlock()
	files.artifacts[identity] = selected
	return true, nil
}

func (files *memoryFiles) RestoreCache(_ context.Context, key, root string) (bool, error) {
	files.mu.Lock()
	defer files.mu.Unlock()
	stored, ok := files.caches[key]
	if !ok {
		return false, nil
	}
	return true, writeTree(root, stored)
}

func (files *memoryFiles) SaveCache(ctx context.Context, spec workflow.CacheSpec, root string) error {
	selected, err := readTree(ctx, root, spec.Paths, nil)
	if err != nil {
		return err
	}
	files.mu.Lock()
	defer files.mu.Unlock()
	files.caches[spec.Key] = selected
	return nil
}

func readTree(ctx context.Context, root string, include, exclude []string) (map[string][]byte, error) {
	names, err := pathglob.Select(ctx, root, include, exclude, 100)
	if err != nil {
		return nil, err
	}
	tree := make(map[string][]byte, len(names))
	for _, name := range names {
		if tree[name], err = os.ReadFile(filepath.Join(root, filepath.FromSlash(name))); err != nil {
			return nil, err
		}
	}
	return tree, nil
}

func writeTree(root string, tree map[string][]byte) error {
	for name, data := range tree {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func newTransferEngine(t *testing.T, backend Backend, workspaces WorkspaceProvider, events EventSink) Engine {
	t.Helper()
	runner, err := New(Options{
		Backends: map[string]Backend{"fake": backend}, Events: events,
		Workspaces: workspaces, Files: newMemoryFiles(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

func writeFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runTransfer(t *testing.T, runner Engine, graph workflow.Workflow) RunResult {
	t.Helper()
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{Concurrency: 4})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestRunTransfersArtifactsBetweenIsolatedWorkspaces(t *testing.T) {
	var buildWorkspace string
	backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
		"build": func(root string, _ int) (int, error) {
			buildWorkspace = root
			writeFile(t, root, "out/app", "binary")
			writeFile(t, root, "out/debug.log", "noise")
			writeFile(t, root, "scratch", "private")
			return 0, nil
		},
		"test": func(root string, _ int) (int, error) {
			if root == buildWorkspace {
				return 1, errors.New("consumer reused the producer workspace")
			}
			if data, err := os.ReadFile(filepath.Join(root, "out", "app")); err != nil || string(data) != "binary" {
				return 1, fmt.Errorf("artifact = %q, %v", data, err)
			}
			for _, name := range []string{"out/debug.log", "scratch"} {
				if _, err := os.Stat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
					return 1, fmt.Errorf("%s leaked into the consumer: %v", name, err)
				}
			}
			return 0, nil
		},
	}}
	workspaces := newFakeWorkspaces(t)
	runner := newTransferEngine(t, backend, workspaces, nil)
	result := runTransfer(t, runner, newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"},
			Artifacts: &workflow.ArtifactSpec{Paths: []string{"out/"}, Exclude: []string{"out/*.log"}}},
		workflow.Job{ID: "test", Action: workflow.Command{Path: "test"},
			Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}},
			Artifacts:    &workflow.ArtifactSpec{Producers: []string{"build"}}},
	))
	if result.Outcome != OutcomeSuccess {
		t.Fatalf("outcome = %s: %#v", result.Outcome, result.Jobs)
	}
	if len(workspaces.prepared) != 2 || len(workspaces.released) != 2 || !slices.Equal(workspaces.finished, []string{result.ID}) {
		t.Fatalf("workspaces prepared=%v released=%v finished=%v", workspaces.prepared, workspaces.released, workspaces.finished)
	}
	for _, path := range workspaces.prepared {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("workspace %s was not released", path)
		}
	}
}

func TestRunInjectsDotenvReportsIntoDependentJobEnvironment(t *testing.T) {
	backend := scriptBackend{
		scripts: map[string]func(string, int) (int, error){
			"build": func(root string, _ int) (int, error) {
				writeFile(t, root, "reports/build.env", "VERSION=2.4\nMODE=from-report\nPIPELINE=value-from-report\n")
				return 0, nil
			},
		},
		checkInvocation: func(invocation JobInvocation) error {
			if invocation.Job.ID != "deploy" {
				return nil
			}
			if invocation.Job.Action.Env["VERSION"] != "2.4" ||
				invocation.Job.Action.Env["MODE"] != "from-report" ||
				invocation.Job.Action.Env["PIPELINE"] != "supplied-pipeline-value" {
				return fmt.Errorf("dotenv environment = %#v", invocation.Job.Action.Env)
			}
			return nil
		},
	}
	runner := newTransferEngine(t, backend, newFakeWorkspaces(t), nil)
	graph := newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"},
			Artifacts: &workflow.ArtifactSpec{DotenvReports: []string{"reports/build.env"}}},
		workflow.Job{ID: "deploy", Action: workflow.Command{Path: "deploy", Env: map[string]string{
			"MODE": "from-job", "PIPELINE": "supplied-pipeline-value",
		}},
			Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}},
			Artifacts: &workflow.ArtifactSpec{
				Producers: []string{"build"}, DotenvInputs: []string{"reports/build.env"},
				DotenvProtected: []string{"PIPELINE"},
			}},
	)
	result := runTransfer(t, runner, graph)
	if result.Outcome != OutcomeSuccess {
		t.Fatalf("outcome = %s: %#v", result.Outcome, result.Jobs)
	}
}

func TestRetryReusesSuccessfulJobAndItsArtifacts(t *testing.T) {
	files := newMemoryFiles()
	var builds, deployments int
	backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
		"build": func(root string, _ int) (int, error) {
			builds++
			writeFile(t, root, "out/site", "site")
			return 0, nil
		},
		"deploy": func(root string, _ int) (int, error) {
			deployments++
			content, err := os.ReadFile(filepath.Join(root, "out", "site"))
			if err != nil || string(content) != "site" {
				return 1, fmt.Errorf("restored site = %q, %v", content, err)
			}
			return 0, nil
		},
	}}
	graph, err := workflow.New([]workflow.Job{
		{ID: "build", Action: workflow.Command{Path: "build"},
			Artifacts: &workflow.ArtifactSpec{Paths: []string{"out"}}},
		{ID: "deploy", Action: workflow.Command{Path: "deploy"}, Manual: true,
			Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}},
			Artifacts:    &workflow.ArtifactSpec{Producers: []string{"build"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	makeRunner := func() Engine {
		t.Helper()
		runner, err := New(Options{
			Backends:   map[string]Backend{"fake": backend},
			Workspaces: newFakeWorkspaces(t),
			Files:      files,
		})
		if err != nil {
			t.Fatal(err)
		}
		return runner
	}
	firstRunner := makeRunner()
	firstPlan, err := firstRunner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := firstRunner.Run(context.Background(), firstPlan.Plan, RunOptions{})
	if err != nil || first.Jobs[0].Status != StatusSuccess || first.Jobs[1].Status != StatusManual {
		t.Fatalf("initial run = %#v, %v", first, err)
	}
	retry := &RetryState{
		SourceRunID: first.ID,
		Jobs: []RetryJob{
			{
				JobID: "build", Status: StatusSuccess, ArtifactsPublished: true,
				Attempt: 1, ArtifactRunID: first.ID,
			},
			{JobID: "deploy", Status: StatusManual},
		},
	}
	secondRunner := makeRunner()
	secondPlan, err := secondRunner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := secondRunner.Run(context.Background(), secondPlan.Plan, RunOptions{
		ApprovedManualJobs: []string{"deploy"}, Retry: retry,
	})
	if err != nil || second.Outcome != OutcomeSuccess {
		t.Fatalf("retry = %#v, %v", second, err)
	}
	if builds != 1 || deployments != 1 || second.Jobs[0].Status != StatusReused ||
		second.Jobs[0].ReusedFrom != first.ID || second.Jobs[0].ArtifactRunID != first.ID ||
		second.Jobs[1].Status != StatusSuccess {
		t.Fatalf("retry did not reuse producer and artifact: builds=%d deploys=%d result=%#v",
			builds, deployments, second)
	}
}

func TestRunPublishesArtifactsOnlyForMatchingCondition(t *testing.T) {
	for _, test := range []struct {
		when      artifact.When
		exitCode  int
		published bool
	}{
		{"", 0, true}, {"", 1, false},
		{artifact.OnFailure, 1, true}, {artifact.OnFailure, 0, false},
		{artifact.Always, 1, true},
	} {
		t.Run(fmt.Sprintf("%s/exit%d", test.when, test.exitCode), func(t *testing.T) {
			backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
				"build": func(root string, _ int) (int, error) {
					writeFile(t, root, "report.txt", "report")
					return test.exitCode, nil
				},
				"inspect": func(root string, _ int) (int, error) {
					_, err := os.Stat(filepath.Join(root, "report.txt"))
					if test.published != (err == nil) {
						return 1, fmt.Errorf("report present = %v, want %v", err == nil, test.published)
					}
					return 0, nil
				},
			}}
			runner := newTransferEngine(t, backend, newFakeWorkspaces(t), nil)
			result := runTransfer(t, runner, newWorkflow(t,
				workflow.Job{ID: "build", Action: workflow.Command{Path: "build"},
					Artifacts: &workflow.ArtifactSpec{Paths: []string{"report.txt"}, When: test.when}},
				workflow.Job{ID: "inspect", Action: workflow.Command{Path: "inspect"},
					Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.Always}},
					Artifacts:    &workflow.ArtifactSpec{Producers: []string{"build"}}},
			))
			for _, job := range result.Jobs {
				if job.JobID == "inspect" && job.Status != StatusSuccess {
					t.Fatalf("inspect = %#v", job)
				}
			}
		})
	}
}

func TestRunRestoresCacheSavedByEarlierRun(t *testing.T) {
	var restored []bool
	backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
		"deps": func(root string, _ int) (int, error) {
			data, err := os.ReadFile(filepath.Join(root, "vendor", "lib"))
			restored = append(restored, err == nil && string(data) == "cached")
			writeFile(t, root, "vendor/lib", "cached")
			return 0, nil
		},
	}}
	runner := newTransferEngine(t, backend, newFakeWorkspaces(t), nil)
	graph := newWorkflow(t, workflow.Job{ID: "deps", Action: workflow.Command{Path: "deps"},
		Caches: []workflow.CacheSpec{{Key: "deps", Paths: []string{"vendor/"}}}})
	for range 2 {
		if result := runTransfer(t, runner, graph); result.Outcome != OutcomeSuccess {
			t.Fatalf("outcome = %s", result.Outcome)
		}
	}
	if !slices.Equal(restored, []bool{false, true}) {
		t.Fatalf("restored = %v", restored)
	}
}

func TestRunReportsKeptFailedWorkspaceAsWarning(t *testing.T) {
	sink := &recordingSink{}
	workspaces := newFakeWorkspaces(t)
	workspaces.keepFailed = true
	backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
		"build": func(string, int) (int, error) { return 1, nil },
	}}
	runner := newTransferEngine(t, backend, workspaces, sink)
	result := runTransfer(t, runner, newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}}))
	if result.Outcome != OutcomeFailed {
		t.Fatalf("outcome = %s", result.Outcome)
	}
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "run.warning" ||
		result.Diagnostics[0].Severity != workflow.SeverityWarning || result.Diagnostics[0].JobID != "build" {
		t.Fatalf("warning diagnostics = %#v", result.Diagnostics)
	}
	for _, event := range sink.events {
		if event.Type == EventWarning && event.JobID == "build" && strings.Contains(event.Message, "kept failed workspace") {
			return
		}
	}
	t.Fatalf("no kept-workspace warning in %#v", sink.events)
}

// partialFiles stores everything but reports skipped entries.
type partialFiles struct{ *memoryFiles }

func (files partialFiles) PublishArtifacts(ctx context.Context, identity JobIdentity, spec workflow.ArtifactSpec, root string) (bool, error) {
	published, err := files.memoryFiles.PublishArtifacts(ctx, identity, spec, root)
	return published, errors.Join(err, fmt.Errorf("%w: artifact link", ErrEntriesSkipped))
}

func (files partialFiles) SaveCache(ctx context.Context, spec workflow.CacheSpec, root string) error {
	return errors.Join(files.memoryFiles.SaveCache(ctx, spec, root), fmt.Errorf("%w: cache link", ErrEntriesSkipped))
}

func TestSkippedEntriesAreWarnings(t *testing.T) {
	var consumed string
	backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
		"build": func(root string, _ int) (int, error) {
			writeFile(t, root, "out/app", "built")
			return 0, nil
		},
		"test": func(root string, _ int) (int, error) {
			data, err := os.ReadFile(filepath.Join(root, "out", "app"))
			consumed = string(data)
			return 0, err
		},
	}}
	runner, err := New(Options{Backends: map[string]Backend{"fake": backend}, Workspaces: newFakeWorkspaces(t), Files: partialFiles{newMemoryFiles()}})
	if err != nil {
		t.Fatal(err)
	}
	result := runTransfer(t, runner, newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"},
			Artifacts: &workflow.ArtifactSpec{Paths: []string{"out/"}}, Caches: []workflow.CacheSpec{{Key: "deps", Paths: []string{"out/"}}}},
		workflow.Job{ID: "test", Action: workflow.Command{Path: "test"},
			Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}},
			Artifacts:    &workflow.ArtifactSpec{Producers: []string{"build"}}},
	))
	if result.Outcome != OutcomeSuccess || consumed != "built" {
		t.Fatalf("outcome = %s, consumed = %q", result.Outcome, consumed)
	}
	for _, want := range []string{"artifact link", "cache link"} {
		if !slices.ContainsFunc(result.Diagnostics, func(item workflow.Diagnostic) bool {
			return item.Code == "run.warning" && item.JobID == "build" && strings.Contains(item.Message, want)
		}) {
			t.Errorf("no %q warning in %#v", want, result.Diagnostics)
		}
	}
}

func TestRunWithoutStoreRejectsFileTransfers(t *testing.T) {
	backend := scriptBackend{}
	runner, err := New(Options{Backends: map[string]Backend{"fake": backend}, Workspaces: newFakeWorkspaces(t)})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"},
		Artifacts: &workflow.ArtifactSpec{Paths: []string{"out/"}}})
	result, err := runner.Run(context.Background(), plan(t, runner, graph), RunOptions{})
	if err != nil || result.Outcome != OutcomeFailed || len(result.Diagnostics) == 0 || result.Diagnostics[0].Code != "run.files.store" {
		t.Fatalf("result = %#v, %v", result, err)
	}
}

func TestPlanWarnsThatSharedWorkspacesDoNotTransferFiles(t *testing.T) {
	runner := newTestEngine(t, &fakeBackend{})
	graph := newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"},
		Artifacts: &workflow.ArtifactSpec{Paths: []string{"out/"}}})
	result, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake"})
	if err != nil || result.Plan == nil {
		t.Fatalf("plan = %#v, %v", result, err)
	}
	codes := make([]string, 0, len(result.Diagnostics))
	for _, item := range result.Diagnostics {
		codes = append(codes, item.Code)
	}
	if !slices.Contains(codes, "plan.files.shared") {
		t.Fatalf("diagnostics = %s", strings.Join(codes, ","))
	}
}

func TestRetriedProducerReplacesEarlierAttemptArtifacts(t *testing.T) {
	backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
		"build": func(root string, attempt int) (int, error) {
			if attempt == 1 {
				writeFile(t, root, "failure.txt", "attempt 1")
				return 1, nil
			}
			return 0, nil
		},
		"inspect": func(root string, _ int) (int, error) {
			if _, err := os.Stat(filepath.Join(root, "failure.txt")); err == nil {
				return 1, errors.New("consumer received artifacts of a superseded attempt")
			}
			return 0, nil
		},
	}}
	runner := newTransferEngine(t, backend, newFakeWorkspaces(t), nil)
	result := runTransfer(t, runner, newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"},
			Retries:   1,
			Artifacts: &workflow.ArtifactSpec{Paths: []string{"failure.txt"}, When: artifact.OnFailure}},
		workflow.Job{ID: "inspect", Action: workflow.Command{Path: "inspect"},
			Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}},
			Artifacts:    &workflow.ArtifactSpec{Producers: []string{"build"}}},
	))
	if result.Outcome != OutcomeSuccess {
		t.Fatalf("outcome = %s: %#v", result.Outcome, result.Jobs)
	}
}

// lostArtifacts fails every artifact restore, as a corrupted store would.
type lostArtifacts struct{ *memoryFiles }

func (lostArtifacts) RestoreArtifacts(context.Context, JobIdentity, string) error {
	return errors.New("blob missing")
}

func TestArtifactRestoreFailureFailsConsumerAsRunnerSystemFailure(t *testing.T) {
	executed := false
	backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
		"build": func(root string, _ int) (int, error) { writeFile(t, root, "out/app", "binary"); return 0, nil },
		"test":  func(string, int) (int, error) { executed = true; return 0, nil },
	}}
	runner, err := New(Options{
		Backends:   map[string]Backend{"fake": backend},
		Workspaces: newFakeWorkspaces(t), Files: lostArtifacts{newMemoryFiles()},
	})
	if err != nil {
		t.Fatal(err)
	}
	result := runTransfer(t, runner, newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}, Artifacts: &workflow.ArtifactSpec{Paths: []string{"out/"}}},
		workflow.Job{ID: "test", Action: workflow.Command{Path: "test"},
			Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}},
			Artifacts:    &workflow.ArtifactSpec{Producers: []string{"build"}}},
	))
	if executed {
		t.Fatal("consumer ran without its artifacts")
	}
	job := result.Jobs[slices.IndexFunc(result.Jobs, func(job JobRunResult) bool { return job.JobID == "test" })]
	if result.Outcome != OutcomeFailed || job.Status != StatusFailed || finalFailureKind(&job) != workflow.FailureRunnerSystem {
		t.Fatalf("outcome = %s, test = %#v", result.Outcome, job)
	}
}

type transientArtifacts struct {
	*memoryFiles
	restores int
}

func (files *transientArtifacts) RestoreArtifacts(ctx context.Context, producer JobIdentity, root string) error {
	files.restores++
	if files.restores == 1 {
		return errors.New("temporary artifact restore failure")
	}
	return files.memoryFiles.RestoreArtifacts(ctx, producer, root)
}

func TestRunnerSystemFailureRetryRestoresArtifactsBeforeExecuting(t *testing.T) {
	executed := 0
	backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
		"build": func(root string, _ int) (int, error) { writeFile(t, root, "out/app", "binary"); return 0, nil },
		"test": func(root string, _ int) (int, error) {
			executed++
			_, err := os.Stat(filepath.Join(root, "out/app"))
			return 0, err
		},
	}}
	files := &transientArtifacts{memoryFiles: newMemoryFiles()}
	runner, err := New(Options{
		Backends: map[string]Backend{"fake": backend}, Workspaces: newFakeWorkspaces(t), Files: files,
	})
	if err != nil {
		t.Fatal(err)
	}
	result := runTransfer(t, runner, newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}, Artifacts: &workflow.ArtifactSpec{Paths: []string{"out/"}}},
		workflow.Job{ID: "test", Action: workflow.Command{Path: "test"},
			Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}},
			Artifacts:    &workflow.ArtifactSpec{Producers: []string{"build"}}, Retries: 1,
			RetryPolicy: &workflow.RetryPolicy{When: []workflow.FailureKind{workflow.FailureRunnerSystem}}},
	))
	job := result.Jobs[slices.IndexFunc(result.Jobs, func(job JobRunResult) bool { return job.JobID == "test" })]
	if result.Outcome != OutcomeSuccess || job.Status != StatusSuccess || len(job.Attempts) != 2 ||
		job.Attempts[0].FailureKind != workflow.FailureRunnerSystem || files.restores != 2 || executed != 1 {
		t.Fatalf("outcome = %s, test = %#v, restores = %d, executions = %d", result.Outcome, job, files.restores, executed)
	}
}

// busyBackend reports that its container could not be confirmed stopped.
type busyBackend struct{ scriptBackend }

func (busyBackend) Execute(context.Context, JobInvocation, JobOutput) (JobResult, error) {
	return JobResult{}, fmt.Errorf("%w: remove container: daemon down", ErrWorkspaceBusy)
}

func TestBusyWorkspaceIsLeftForPruning(t *testing.T) {
	workspaces := newFakeWorkspaces(t)
	runner := newTransferEngine(t, busyBackend{}, workspaces, nil)
	result, err := runner.Run(context.Background(), plan(t, runner, newWorkflow(t, workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}})), RunOptions{})
	if err == nil {
		t.Fatalf("busy workspace was not an infrastructure error: %#v", result)
	}
	if len(workspaces.prepared) != 1 || len(workspaces.released) != 0 {
		t.Fatalf("prepared %v released %v", workspaces.prepared, workspaces.released)
	}
	if _, err := os.Stat(workspaces.prepared[0]); err != nil {
		t.Fatalf("busy workspace removed: %v", err)
	}
	if !slices.ContainsFunc(result.Diagnostics, func(item workflow.Diagnostic) bool {
		return item.Code == "run.warning" && strings.Contains(item.Message, "left workspace")
	}) {
		t.Fatalf("diagnostics = %#v", result.Diagnostics)
	}
}

func TestChildRestoresArtifactsFromAncestorRuns(t *testing.T) {
	const rootID = "0123456789abcdef0123456789abcdef"
	for _, test := range []struct {
		name     string
		exitCode int
		when     artifact.When
		empty    bool
		success  bool
	}{
		{"success", 0, "", false, true},
		{"failed producer with always artifacts", 1, artifact.Always, false, false},
		{"producer published nothing", 0, "", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			executed := false
			backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
				"build": func(root string, _ int) (int, error) {
					if test.empty {
						return 0, nil
					}
					writeFile(t, root, "out/app", "binary")
					writeFile(t, root, "out/root", "root")
					return test.exitCode, nil
				},
				"prep": func(root string, _ int) (int, error) { writeFile(t, root, "out/app", "local"); return 0, nil },
				"use": func(root string, _ int) (int, error) {
					executed = true
					// Local producers are restored after upstream ones and overwrite them.
					for name, want := range map[string]string{"app": "local", "root": "root"} {
						if data, err := os.ReadFile(filepath.Join(root, "out", name)); err != nil || string(data) != want {
							return 1, fmt.Errorf("%s = %q, %v", name, data, err)
						}
					}
					return 0, nil
				},
			}}
			grandchild := newWorkflow(t, workflow.Job{ID: "prep", Action: workflow.Command{Path: "prep"},
				Artifacts: &workflow.ArtifactSpec{Paths: []string{"out/"}}}, workflow.Job{ID: "use", Action: workflow.Command{Path: "use"},
				Dependencies: []workflow.Dependency{{JobID: "prep", Condition: workflow.OnSuccess}},
				Artifacts: &workflow.ArtifactSpec{Producers: []string{"prep"}, Upstream: []workflow.UpstreamProducer{
					{RunID: rootID, JobID: "build"},
					{RunID: rootID, JobID: "absent", Optional: true},
				}}})
			child := newWorkflow(t, workflow.Job{ID: "nested", Trigger: &workflow.Trigger{Workflow: &grandchild, Strategy: "depend"}})
			parent := newWorkflow(t,
				workflow.Job{ID: "build", Action: workflow.Command{Path: "build"},
					Artifacts: &workflow.ArtifactSpec{Paths: []string{"out/"}, When: test.when}},
				workflow.Job{ID: "child", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "depend"},
					Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.Always}}},
			)
			runner := newTransferEngine(t, backend, newFakeWorkspaces(t), nil)
			result, err := runner.Run(context.Background(), plan(t, runner, parent), RunOptions{Concurrency: 4, RunID: rootID})
			if err != nil || len(result.Children) != 1 || len(result.Children[0].Children) != 1 {
				t.Fatalf("run = %#v, %v", result, err)
			}
			use := result.Children[0].Children[0].Jobs[1]
			if test.success != (use.Status == StatusSuccess) || executed != test.success {
				t.Fatalf("use = %#v, executed = %v", use, executed)
			}
			if !test.success && finalFailureKind(&use) != workflow.FailureRunnerSystem {
				t.Fatalf("failure kind = %s", finalFailureKind(&use))
			}
		})
	}
}

func TestRunRejectsUpstreamProducersOutsideAncestorRuns(t *testing.T) {
	child := newWorkflow(t, workflow.Job{ID: "use", Action: workflow.Command{Path: "use"},
		Artifacts: &workflow.ArtifactSpec{Upstream: []workflow.UpstreamProducer{{RunID: "fedcba9876543210fedcba9876543210", JobID: "build"}}}})
	parent := newWorkflow(t, workflow.Job{ID: "child", Trigger: &workflow.Trigger{Workflow: &child}})
	runner := newTransferEngine(t, scriptBackend{}, newFakeWorkspaces(t), nil)
	result := runTransfer(t, runner, parent)
	if result.Outcome != OutcomeFailed || len(result.Diagnostics) == 0 || result.Diagnostics[0].Code != "run.artifacts.upstream" {
		t.Fatalf("result = %#v", result)
	}
}

func TestRunRejectsUpstreamProducersInSharedWorkspace(t *testing.T) {
	const rootID = "0123456789abcdef0123456789abcdef"
	child := newWorkflow(t, workflow.Job{ID: "use", Action: workflow.Command{Path: "use"},
		Artifacts: &workflow.ArtifactSpec{Upstream: []workflow.UpstreamProducer{{RunID: rootID, JobID: "build"}}}})
	parent := newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}},
		workflow.Job{ID: "child", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "depend"},
			Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}}},
	)
	executed := false
	backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
		"build": func(string, int) (int, error) { executed = true; return 0, nil },
	}}
	runner := newTransferEngine(t, backend, nil, nil)
	result, err := runner.Run(context.Background(), plan(t, runner, parent), RunOptions{RunID: rootID})
	if err != nil || executed || result.Outcome != OutcomeFailed || len(result.Diagnostics) == 0 ||
		result.Diagnostics[0].Code != "run.artifacts.upstream" || result.Diagnostics[0].JobID != "use" {
		t.Fatalf("run = %#v, executed = %v, %v", result, executed, err)
	}
}

func TestAttemptValuesAreBoundPerAttempt(t *testing.T) {
	id, started := workflow.AttemptIDPlaceholder, workflow.AttemptStartPlaceholder
	var mu sync.Mutex
	seen := make(map[string]string)
	attempts := make(map[string]int)
	backend := extensionBackend{execute: func(_ context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
		mu.Lock()
		defer mu.Unlock()
		job := invocation.Job
		key := fmt.Sprintf("%s-a%d", job.ID, invocation.Attempt)
		attempts[key]++
		value := job.Action.Env["ID"]
		if number, err := strconv.ParseUint(value, 10, 53); err != nil || number == 0 || value != invocation.Identity.NumericID() {
			return JobResult{}, fmt.Errorf("attempt ID = %q, %v", value, err)
		}
		if previous, exists := seen[key]; exists && previous != value {
			return JobResult{}, fmt.Errorf("attempt %s changed its ID from %s to %s", key, previous, value)
		}
		seen[key] = value
		if job.Action.Env["STARTED"] != "1970-01-01T00:01:40Z" || !slices.Equal(job.Action.Args, []string{"-c", "echo " + value}) {
			return JobResult{}, fmt.Errorf("unbound command %#v", job.Action)
		}
		if job.ID == "deploy" {
			if job.Action.Env["FROM"] != seen["build-a2"] {
				return JobResult{}, fmt.Errorf("dotenv value = %q, want producer attempt %q", job.Action.Env["FROM"], seen["build-a2"])
			}
			return JobResult{}, nil
		}
		if job.Services[0].Variables["ID"] != value {
			return JobResult{}, fmt.Errorf("service variables = %v", job.Services[0].Variables)
		}
		writeFile(t, invocation.Workspace, "out-"+value+"/file", value)
		writeFile(t, invocation.Workspace, value+".env", "FROM="+value+"\n")
		return JobResult{ExitCode: 2 - invocation.Attempt}, nil
	}}
	files := newMemoryFiles()
	runner := extensionEngine(t, backend, Options{Workspaces: newFakeWorkspaces(t), Files: files})
	command := workflow.Command{Path: "sh", Args: []string{"-c", "echo " + id}, Env: map[string]string{"ID": id, "STARTED": started}, Image: "image"}
	graph := newWorkflow(t,
		workflow.Job{ID: "build", Action: command, Retries: 1,
			Hooks:    &workflow.Hooks{PreBuild: []workflow.Command{command}},
			Services: []workflow.Service{{Image: "redis", Aliases: []string{"redis"}, Variables: map[string]string{"ID": id}}},
			Artifacts: &workflow.ArtifactSpec{
				Name: "build-" + id, Paths: []string{"out-" + id}, DotenvReports: []string{id + ".env"},
			},
			Caches: []workflow.CacheSpec{{Key: "key-" + id, Paths: []string{"out-" + id}}},
		},
		workflow.Job{ID: "deploy", Action: command,
			Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}},
			Artifacts:    &workflow.ArtifactSpec{Producers: []string{"build"}, DotenvInputs: []string{id + ".env"}}},
	)
	planned := plan(t, runner, graph)
	result, err := runner.Run(context.Background(), planned, RunOptions{Clock: newManualClock()})
	if err != nil || result.Outcome != OutcomeSuccess {
		t.Fatalf("run = %#v, %v", result, err)
	}
	if attempts["build-a1"] != 1 || attempts["build-a2"] != 2 || seen["build-a1"] == seen["build-a2"] || seen["build-a2"] == seen["deploy-a1"] {
		t.Fatalf("attempts = %v, IDs = %v", attempts, seen)
	}
	if files.caches["key-"+seen["build-a2"]]["out-"+seen["build-a2"]+"/file"] == nil || len(files.artifacts[JobIdentity{RunID: result.ID, JobID: "build", Attempt: 2}]) != 2 {
		t.Fatalf("caches = %v, artifacts = %v", files.caches, files.artifacts)
	}
	if env := planned.Jobs()[0].Job().Action.Env; env["ID"] != id || env["STARTED"] != started {
		t.Fatalf("run changed the plan: %v", env)
	}
}
