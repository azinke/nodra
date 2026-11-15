package workflow

import (
	"errors"
	"testing"
)

func TestNewDefensivelyCopiesJobs(t *testing.T) {
	args := []string{"-c", "echo hello"}
	env := map[string]string{"MODE": "original"}
	dependencies := []Dependency{{JobID: "build", Condition: OnSuccess}}
	group := &Group{Name: "Build", Order: 2}
	jobs := []Job{
		{ID: "build", Action: Command{Path: "sh", Args: args, Env: env}, Group: group},
		{ID: "test", Action: Command{Path: "go"}, Dependencies: dependencies},
	}

	workflow, err := New(jobs)
	if err != nil {
		t.Fatal(err)
	}
	args[1] = "changed"
	env["MODE"] = "changed"
	dependencies[0].JobID = "changed"
	jobs[0].Action.Path = "changed"
	group.Name = "changed"

	returned, ok := workflow.Job("build")
	if !ok {
		t.Fatal("expected build job")
	}
	returned.Action.Args[0] = "changed"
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
		original.Group == nil || *original.Group != (Group{Name: "Build", Order: 2}) {
		t.Fatalf("workflow retained caller-owned command data: %#v", original.Action)
	}
	if testJob.Dependencies[0].JobID != "build" {
		t.Fatalf("workflow retained caller-owned dependency data: %#v", testJob.Dependencies)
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
