package workflow

import (
	"errors"
	"testing"
)

func TestNewDefensivelyCopiesJobs(t *testing.T) {
	args := []string{"-c", "echo hello"}
	entrypoint := []string{WorkspacePlaceholder + "/entrypoint", "-c"}
	previewStarts := []int{1, 3}
	previewEnds := []int{2, 3}
	env := map[string]string{"MODE": "original"}
	dependencies := []Dependency{{JobID: "build", Condition: OnSuccess}}
	group := &Group{Name: "Build", Order: 2}
	jobs := []Job{
		{ID: "build", Action: Command{
			Path: "sh", Args: args, Env: env, ImageEntrypoint: entrypoint,
			PreviewAtRuntime: true, PreviewLineStarts: previewStarts, PreviewLineEnds: previewEnds,
		}, Group: group},
		{ID: "test", Action: Command{Path: "go"}, Dependencies: dependencies},
	}

	workflow, err := New(jobs)
	if err != nil {
		t.Fatal(err)
	}
	args[1] = "changed"
	entrypoint[0] = "changed"
	previewStarts[0] = 99
	previewEnds[0] = 99
	env["MODE"] = "changed"
	dependencies[0].JobID = "changed"
	jobs[0].Action.Path = "changed"
	group.Name = "changed"

	returned, ok := workflow.Job("build")
	if !ok {
		t.Fatal("expected build job")
	}
	returned.Action.Args[0] = "changed"
	returned.Action.ImageEntrypoint[1] = "changed"
	returned.Action.PreviewLineStarts[0] = 98
	returned.Action.PreviewLineEnds[0] = 98
	returned.Action.Env["MODE"] = "returned"
	returned.Group.Name = "returned"
	returnedDependencies, ok := workflow.Job("test")
	if !ok {
		t.Fatal("expected test job")
	}
	returnedDependencies.Dependencies[0].JobID = "changed"

	original, _ := workflow.Job("build")
	testJob, _ := workflow.Job("test")
	if original.Action.Path != "sh" || original.Action.Args[1] != "echo hello" || original.Action.Env["MODE"] != "original" ||
		original.Action.ImageEntrypoint[0] != WorkspacePlaceholder+"/entrypoint" || original.Action.ImageEntrypoint[1] != "-c" ||
		!original.Action.PreviewAtRuntime || original.Action.PreviewLineStarts[0] != 1 || original.Action.PreviewLineEnds[0] != 2 ||
		original.Group == nil || *original.Group != (Group{Name: "Build", Order: 2}) {
		t.Fatalf("workflow retained caller-owned command data: %#v", original.Action)
	}
	if got := BindWorkspace(original.Action, "/workspace").ImageEntrypoint[0]; got != "/workspace/entrypoint" {
		t.Fatalf("bound entrypoint = %q", got)
	}
	if testJob.Dependencies[0].JobID != "build" {
		t.Fatalf("workflow retained caller-owned dependency data: %#v", testJob.Dependencies)
	}
}

func TestNewWithMetadataReturnsImmutableWorkflowMetadata(t *testing.T) {
	expand := false
	variables := []VariableDefinition{{
		Name: "DEPLOY_TARGET", Description: "Deployment destination",
		Options: []string{"staging", "production"}, Expand: &expand,
	}}
	jobs := []Job{{ID: "deploy", Description: "Deploy the application", Action: Command{Path: "deploy"}}}
	model, err := NewWithMetadata(jobs, "Release", variables)
	if err != nil {
		t.Fatal(err)
	}
	if model.Name() != "Release" {
		t.Fatalf("Name() = %q", model.Name())
	}
	jobs[0].Description = "changed"
	variables[0].Options[0] = "changed"
	expand = true
	gotVariables := model.Variables()
	if got, _ := model.Job("deploy"); got.Description != "Deploy the application" {
		t.Fatalf("job description changed after construction: %q", got.Description)
	}
	if len(gotVariables) != 1 || gotVariables[0].Name != "DEPLOY_TARGET" ||
		gotVariables[0].Options[0] != "staging" || gotVariables[0].Expand == nil || *gotVariables[0].Expand {
		t.Fatalf("metadata changed after construction: %#v", gotVariables)
	}
	gotVariables[0].Options[0] = "returned"
	*gotVariables[0].Expand = true
	if got := model.Variables()[0]; got.Options[0] != "staging" || *got.Expand {
		t.Fatalf("Variables() exposed mutable metadata: %#v", got)
	}

	legacy, err := New([]Job{{ID: "legacy", Action: Command{Path: "true"}}})
	if err != nil || legacy.Name() != "" || len(legacy.Variables()) != 0 {
		t.Fatalf("New compatibility changed: workflow=%#v err=%v", legacy, err)
	}
}

func TestNewWithPoliciesDefensivelyCopiesRuntimePolicies(t *testing.T) {
	allowedCodes := []int{17, 18}
	retryKinds := []FailureKind{FailureScript}
	retryCodes := []int{23}
	retry := &RetryPolicy{When: retryKinds, ExitCodes: retryCodes}
	model, err := NewWithPolicies([]Job{{
		ID: "deploy", Action: Command{Path: "deploy"}, Manual: true,
		ManualConfirmation: "Confirm deployment", AllowFailureExitCodes: allowedCodes,
		Retries: 2, RetryPolicy: retry, ResourceGroup: "deploy",
	}}, "release", nil, Policies{AutoCancel: AutoCancelPolicy{
		OnNewCommit: AutoCancelInterruptible, OnJobFailure: AutoCancelOnJobFailureAll,
	}})
	if err != nil {
		t.Fatal(err)
	}

	allowedCodes[0] = 0
	retryKinds[0] = FailureCanceled
	retryCodes[0] = 0
	retry.When[0] = FailureCanceled
	retry.ExitCodes[0] = 0
	job, ok := model.Job("deploy")
	if !ok || job.AllowFailureExitCodes[0] != 17 || job.RetryPolicy.When[0] != FailureScript ||
		job.RetryPolicy.ExitCodes[0] != 23 {
		t.Fatalf("constructor retained mutable policy data: %#v", job)
	}
	job.AllowFailureExitCodes[1] = 0
	job.RetryPolicy.When[0] = FailureCanceled
	job.RetryPolicy.ExitCodes[0] = 0
	job, _ = model.Job("deploy")
	if job.AllowFailureExitCodes[1] != 18 || job.RetryPolicy.When[0] != FailureScript ||
		job.RetryPolicy.ExitCodes[0] != 23 {
		t.Fatalf("Job() exposed mutable policy data: %#v", job)
	}
}

func TestNewRejectsInvalidGraph(t *testing.T) {
	tests := []struct {
		name string
		jobs []Job
		code string
	}{
		{
			name: "negative timeout",
			jobs: []Job{{ID: "build", Action: Command{Path: "go", Timeout: -1}}},
			code: "workflow.timeout.negative",
		},
		{
			name: "duplicate IDs",
			jobs: []Job{
				{ID: "build", Action: Command{Path: "go"}},
				{ID: "build", Action: Command{Path: "make"}},
			},
			code: "workflow.job_id.duplicate",
		},
		{
			name: "missing dependency",
			jobs: []Job{{ID: "test", Action: Command{Path: "go"}, Dependencies: []Dependency{{JobID: "build", Condition: OnSuccess}}}},
			code: "workflow.dependency.missing",
		},
		{
			name: "cycle",
			jobs: []Job{
				{ID: "a", Action: Command{Path: "true"}, Dependencies: []Dependency{{JobID: "b", Condition: Always}}},
				{ID: "b", Action: Command{Path: "true"}, Dependencies: []Dependency{{JobID: "a", Condition: Always}}},
			},
			code: "workflow.cycle",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := New(test.jobs)
			var validationError *ValidationError
			if !errors.As(err, &validationError) {
				t.Fatalf("New() error = %v, want ValidationError", err)
			}
			for _, diagnostic := range validationError.Diagnostics() {
				if diagnostic.Code == test.code {
					return
				}
			}
			t.Fatalf("diagnostics do not include %q: %#v", test.code, validationError.Diagnostics())
		})
	}
}

func TestOptionalMissingDependencyIsAllowed(t *testing.T) {
	_, err := New([]Job{{
		ID:     "test",
		Action: Command{Path: "go"},
		Dependencies: []Dependency{{
			JobID:     "not-present",
			Condition: OnSuccess,
			Optional:  true,
		}},
	}})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
}

func TestBindWorkspaceValueSubstitutesRootAndParent(t *testing.T) {
	value := WorkspacePlaceholder + "/out:" + WorkspaceParentPlaceholder
	if got := BindWorkspaceValue(value, "/builds/job"); got != "/builds/job/out:/builds" {
		t.Errorf("bound value = %q", got)
	}
	if got := BindWorkspaceValue(WorkspaceParentPlaceholder, "/workspace"); got != "/" {
		t.Errorf("container parent = %q", got)
	}
	job := CloneJob(Job{ID: "job", Action: Command{Path: value}})
	if job.Action.Path != value {
		t.Errorf("clone changed placeholders to %q", job.Action.Path)
	}
}

func TestPathPatternsAcceptOnlyAttemptPlaceholders(t *testing.T) {
	for pattern, valid := range map[string]bool{
		"out-" + AttemptIDPlaceholder + "/**":       true,
		"{a,b}/" + AttemptStartPlaceholder + ".log": true,
		WorkspaceParentPlaceholder + "/out":         false,
		"{{nod.unknown}}":                           false,
		"../" + AttemptIDPlaceholder:                false,
	} {
		_, err := New([]Job{{ID: "job", Action: Command{Path: "run"}, Artifacts: &ArtifactSpec{Paths: []string{pattern}}}})
		if (err == nil) != valid {
			t.Errorf("pattern %q: error = %v, want valid %t", pattern, err, valid)
		}
	}
}
