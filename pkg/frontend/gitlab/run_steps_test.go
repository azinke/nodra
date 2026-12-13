package gitlab

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"gopkg.in/yaml.v3"
)

func TestInterpolateFunctionInputExpressionsAcceptsNumberTypes(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  string
	}{
		{name: "int", value: int(1), want: "1"},
		{name: "int8", value: int8(2), want: "2"},
		{name: "int16", value: int16(3), want: "3"},
		{name: "int32", value: int32(4), want: "4"},
		{name: "int64", value: int64(5), want: "5"},
		{name: "uint", value: uint(6), want: "6"},
		{name: "uint8", value: uint8(7), want: "7"},
		{name: "uint16", value: uint16(8), want: "8"},
		{name: "uint32", value: uint32(9), want: "9"},
		{name: "uint64", value: uint64(10), want: "10"},
		{name: "float32", value: float32(1.25), want: "1.25"},
		{name: "float64", value: float64(2.5), want: "2.5"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			node := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "${{ inputs.number }}"}
			if err := interpolateFunctionInputExpressions(node, map[string]any{"number": test.value}); err != nil {
				t.Fatal(err)
			}
			if node.Value != test.want {
				t.Fatalf("interpolated value = %q, want %q", node.Value, test.want)
			}
		})
	}
}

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

func TestRunStepSourceBudgetAndReuse(t *testing.T) {
	for _, test := range []struct {
		name        string
		limit       int
		second      string
		wantCalls   int
		wantMessage string
		changeData  bool
	}{
		{"reuse at limit", 2, "gitlab.test/group/step@v1", 2, "", false},
		{"alias at limit", 2, "gitlab.test/group/step@v2", 2, "", false},
		{"reuse below limit", 3, "gitlab.test/group/step@v1", 2, "", false},
		{"new source at limit", 2, "gitlab.test/group/other@v1", 2, "exceeds 2 source files", false},
		{"changed source at limit", 2, "gitlab.test/group/step@v1", 2, "different content", true},
		{"changed source below limit", 3, "gitlab.test/group/step@v1", 2, "different content", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			config := `job:
  run:
    - name: first
      func: gitlab.test/group/step@v1
      inputs: {message: first}
    - name: second
      func: ` + test.second + `
      inputs: {message: second}
`
			if err := os.WriteFile(filepath.Join(root, ".gitlab-ci.yml"), []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			calls := 0
			resolver := resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
				calls++
				data := "spec:\n  inputs:\n    message: {type: string}\n---\nexec: {command: [echo, '${{ inputs.message }}']}\n"
				if test.changeData && calls == 2 {
					data += "\n"
				}
				return ResolvedSource{Identity: request.Project, Data: []byte(data)}, nil
			})
			result, err := (Frontend{Resolver: resolver, MaxSourceFiles: test.limit}).Load(context.Background(), engine.LoadRequest{
				File: ".gitlab-ci.yml", Workspace: root,
			})
			if err != nil {
				t.Fatal(err)
			}
			if calls != test.wantCalls {
				t.Fatalf("resolver calls = %d, want %d", calls, test.wantCalls)
			}
			if test.wantMessage != "" {
				if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, test.wantMessage) {
					t.Fatalf("diagnostics = %#v, want %q", result.Diagnostics, test.wantMessage)
				}
				return
			}
			if len(result.Diagnostics) != 0 {
				t.Fatalf("load diagnostics = %#v", result.Diagnostics)
			}
			job, ok := result.Workflow.Job("job")
			if !ok || len(job.Steps) != 2 || len(job.Steps[0].Command.Args) != 1 ||
				job.Steps[0].Command.Args[0] != "first" || len(job.Steps[1].Command.Args) != 1 ||
				job.Steps[1].Command.Args[0] != "second" {
				t.Fatalf("expanded steps = %#v", job.Steps)
			}
		})
	}
}

func TestRunStepReuseAtSourceByteLimit(t *testing.T) {
	data := []byte("script: echo ok\n")
	loader := newTestSourceLoader(t, resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
		return ResolvedSource{Identity: request.Project, Data: data}, nil
	}))
	loader.bytesRead = MaxSourceBytes
	loader.sources["group/step"] = engine.Source{Identity: "group/step", Digest: sourceDigest(data)}
	resolver := &runStepResolver{loader: loader}
	steps := []any{map[string]any{"name": "first", "step": "gitlab.test/group/step@v1"}}
	if _, _, err := runSteps(steps, nil, nil, "", resolver); err != nil {
		t.Fatalf("reused source at byte limit: %v", err)
	}
	steps = []any{map[string]any{"name": "other", "step": "gitlab.test/group/other@v1"}}
	if _, _, err := runSteps(steps, nil, nil, "", resolver); err == nil || !strings.Contains(err.Error(), "exceeds 8 MiB") {
		t.Fatalf("new source at byte limit: %v", err)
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
