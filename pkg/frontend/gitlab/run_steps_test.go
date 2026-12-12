package gitlab

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestLoadRunStepReferencesAndNestedInputs(t *testing.T) {
	var requests []SourceRequest
	resolver := resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
		requests = append(requests, request)
		var data []byte
		switch request.Project {
		case "group/wrapper":
			data = []byte(`spec:
  inputs:
    message:
      type: string
---
run:
  - name: echo
    script: echo "$[[ inputs.message ]]"
  - name: nested
    func: group/leaf@v2
    inputs: {message: "$[[ inputs.message ]]"}
`)
		case "group/leaf":
			data = []byte(`spec:
  inputs:
    message:
      type: string
---
exec:
  command: ["echo", "${{ inputs.message }}"]
`)
		default:
			t.Fatalf("unexpected step project %q", request.Project)
		}
		return ResolvedSource{
			Identity: "gitlab+" + request.Host + "/" + request.Project + "@" + request.Ref + "/" + request.File,
			Data:     data,
			Repository: &RepositoryContext{
				Host: request.Host, Project: request.Project, Ref: testCommit,
			},
		}, nil
	})
	root := t.TempDir()
	config := []byte(`job:
  run:
    - name: reusable
      func: gitlab.test/group/wrapper@v1
      inputs: {message: "Hello $VALUE"}
`)
	if err := os.WriteFile(filepath.Join(root, ".gitlab-ci.yml"), config, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := (Frontend{Resolver: resolver}).Load(context.Background(), engine.LoadRequest{
		File: ".gitlab-ci.yml", Workspace: root, Variables: map[string]string{"VALUE": "local"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok || len(job.Steps) != 2 {
		t.Fatalf("job steps = %#v", job.Steps)
	}
	if job.Steps[0].Name != "reusable/echo" || job.Steps[0].Command.Preview != `echo "Hello local"` {
		t.Errorf("first expanded step = %#v", job.Steps[0])
	}
	if job.Steps[1].Name != "reusable/nested" || job.Steps[1].Command.Path != "echo" ||
		len(job.Steps[1].Command.Args) != 1 || job.Steps[1].Command.Args[0] != "Hello local" {
		t.Errorf("nested expanded step = %#v", job.Steps[1])
	}
	if len(requests) != 2 ||
		requests[0].Host != "gitlab.test" || requests[0].Project != "group/wrapper" || requests[0].Ref != "v1" || requests[0].File != "steps/func.yml" ||
		requests[1].Host != "gitlab.test" || requests[1].Project != "group/leaf" || requests[1].Ref != "v2" || requests[1].File != "steps/func.yml" {
		t.Fatalf("step source requests = %#v", requests)
	}
	if len(result.Sources) != 3 {
		t.Fatalf("source manifest = %#v, want root and two step sources", result.Sources)
	}
	found := map[string]bool{}
	for _, source := range result.Sources {
		found[source.Identity] = true
	}
	for _, identity := range []string{
		"gitlab+gitlab.test/group/wrapper@v1/steps/func.yml",
		"gitlab+gitlab.test/group/leaf@v2/steps/func.yml",
	} {
		if !found[identity] {
			t.Errorf("source manifest does not contain %q: %#v", identity, result.Sources)
		}
	}
}

func TestRunStepReferenceCycleIsRejected(t *testing.T) {
	resolver := resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
		return ResolvedSource{
			Identity: "same-step",
			Data:     []byte("run: [{name: recur, step: group/loop@v1}]\n"),
			Repository: &RepositoryContext{
				Host: request.Host, Project: request.Project, Ref: testCommit,
			},
		}, nil
	})
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitlab-ci.yml"), []byte("job: {run: [{name: loop, step: group/loop@v1}]}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := (Frontend{Resolver: resolver}).Load(context.Background(), engine.LoadRequest{
		File: ".gitlab-ci.yml", Workspace: root,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, "reference cycle") {
		t.Fatalf("cycle diagnostics = %#v", result.Diagnostics)
	}
}

func TestRunStepReferenceUsesDeclaringProjectHost(t *testing.T) {
	var stepRequest SourceRequest
	resolver := resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
		if request.File == "ci.yml" {
			return ResolvedSource{
				Identity: "remote-config",
				Data:     []byte("job: {run: [{name: reusable, step: group/step@v1}]}\n"),
				Repository: &RepositoryContext{
					Host: "gitlab.test", Project: "group/config", Ref: testCommit,
				},
			}, nil
		}
		stepRequest = request
		return ResolvedSource{
			Identity: "remote-step",
			Data:     []byte("script: echo remote\n"),
			Repository: &RepositoryContext{
				Host: request.Host, Project: request.Project, Ref: testCommit,
			},
		}, nil
	})
	root := t.TempDir()
	config := []byte("include: {project: group/config, ref: main, file: ci.yml}\n")
	if err := os.WriteFile(filepath.Join(root, ".gitlab-ci.yml"), config, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := (Frontend{Resolver: resolver}).Load(context.Background(), engine.LoadRequest{
		File: ".gitlab-ci.yml", Workspace: root,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	if stepRequest.Host != "gitlab.test" || stepRequest.Project != "group/step" || stepRequest.Ref != "v1" {
		t.Fatalf("step source request = %#v", stepRequest)
	}
}
