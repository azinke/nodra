package gitlab

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"gopkg.in/yaml.v3"
)

func TestSpecIncludeResolvesInputOnlyFilesInDeclaringRepository(t *testing.T) {
	loader := newTestSourceLoader(t, resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
		var source ResolvedSource
		switch {
		case request.URL == "https://example.test/inputs.yml":
			source.Identity = request.URL
			source.Data = []byte("inputs:\n  region: {default: eu-west}\n")
		case request.Project == "group/templates" && request.File == "definitions.yml" && request.Ref == testCommit:
			source.Identity = "ref/local"
			source.Data = []byte("inputs:\n  tier: {default: staging}\n")
		case request.Project == "group/inputs" && request.File == "limits.yml" && request.Ref == "main":
			source.Identity = "ref/project"
			source.Data = []byte("inputs:\n  limit: {type: number, default: 7}\n")
		default:
			t.Fatalf("unexpected request = %+v", request)
		}
		return source, nil
	}))
	data := []byte(`spec:
  include:
    - local: /definitions.yml
    - remote: https://example.test/inputs.yml
    - project: group/inputs
      ref: main
      file: /limits.yml
  inputs:
    name: {default: deploy}
---
$[[ inputs.name ]]:
  script: 'echo $[[ inputs.tier ]] $[[ inputs.region ]] $[[ inputs.limit ]]'
`)
	config, err := loader.loadData("declaring", data, nil, &RepositoryContext{Host: "example.test", Project: "group/templates", Ref: testCommit}, true)
	if err != nil {
		t.Fatal(err)
	}
	job := configMap(config["deploy"])
	if job["script"] != "echo staging eu-west 7" || len(loader.sourceManifest()) != 4 {
		t.Fatalf("config = %#v, sources = %+v", config, loader.sourceManifest())
	}
}

func TestLocalSpecIncludeRejectsDuplicateInputsAndJobFiles(t *testing.T) {
	loader := newTestSourceLoader(t, nil)
	file := filepath.Join(loader.root, "inputs.yml")
	if err := os.WriteFile(file, []byte("inputs:\n  deploy: {default: staging}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	data := []byte("spec:\n  include: [{local: /inputs.yml}]\n  inputs:\n    deploy: {default: production}\n---\njob: {script: echo example}\n")
	if _, err := loader.loadData("root", data, nil, nil, false); err == nil || !strings.Contains(err.Error(), "duplicate input") {
		t.Fatalf("duplicate definition error = %v", err)
	}
	if err := os.WriteFile(file, []byte("deploy: {script: echo unrelated}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loader.loadData("root", data, nil, nil, false); err == nil || !strings.Contains(err.Error(), "must contain only an inputs mapping") {
		t.Fatalf("external job source error = %v", err)
	}
	if err := os.WriteFile(file, []byte("inputs:\n  region: {default: eu-west}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loader.loadData("root", data, nil, nil, false); err != nil {
		t.Fatalf("disjoint local definitions: %v", err)
	}
}

func TestComponentInterpolationIsScopedToInvokedTemplate(t *testing.T) {
	for _, version := range []string{"", "1.2.3"} {
		t.Run(version, func(t *testing.T) {
			loader := newTestSourceLoader(t, resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
				if request.Component != "build" || request.Host != "example.test" || request.Ref != "main" {
					t.Fatalf("source request = %+v", request)
				}
				return ResolvedSource{
					Identity: "component", Repository: &RepositoryContext{Ref: testCommit}, ComponentVersion: version,
					Data: []byte(`spec:
  component: [name, reference, sha, version]
---
'$[[ component.name ]]-job':
  script: 'echo $[[ component.reference ]] $[[ component.version ]] $[[ component.sha | truncate(0,8) ]]'
  variables:
    VERSION: $[[ component.version ]]
`),
				}, nil
			}))
			loader.variables["CI_SERVER_FQDN"] = "example.test"
			config, err := loader.loadData("root", []byte("include:\n  component: $CI_SERVER_FQDN/group/templates/build@main\n"), nil, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			job := configMap(config["build-job"])
			got, exists := configMap(job["variables"])["VERSION"]
			var want any
			if version != "" {
				want = version
			}
			if job["script"] != fmt.Sprintf("echo main %s %.8s", version, testCommit) || exists != (version != "") || got != want {
				t.Fatalf("component script and variables = %+v", job)
			}
		})
	}
}

func TestComponentConditionalInputDefaultFallback(t *testing.T) {
	for _, tt := range []struct {
		name, inputs, want string
	}{
		{"fallback", "", "happy"},
		{"condition", "\n    inputs: {test: \"no\"}", "alright"},
		{"override", "\n    inputs: {example: custom}", "custom"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			loader := newTestSourceLoader(t, resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
				return ResolvedSource{
					Identity: "component", Repository: &RepositoryContext{Ref: testCommit},
					Data: []byte(`spec:
  inputs:
    test: {type: string, default: "yes"}
    example:
      type: string
      rules:
        - if: '$[[ inputs.test ]] == "no"'
          default: alright
        - default: happy
---
job:
  script: 'echo $[[ inputs.example ]]'
`),
				}, nil
			}))
			root := "include:\n  - component: example.test/group/templates/build@main" + tt.inputs + "\n"
			config, err := loader.loadData("root", []byte(root), nil, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			if script := configMap(config["job"])["script"]; script != "echo "+tt.want {
				t.Fatalf("script = %v, want echo %s", script, tt.want)
			}
		})
	}
}

func TestMergedGitLabSourceInterpolatesIncludesAndPreservesMatrixOrder(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"jobs.yml": `.shared:
  script: [echo shared]
`,
		".gitlab-ci.yml": `spec:
  inputs:
    job: {default: build}
---
include: jobs.yml
$[[ inputs.job ]]:
  script: !reference [.shared, script]
  parallel:
    matrix:
      - ZONE: [west]
        ARCH: [arm64]
  custom_key_without_backend: true
`,
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	request := engine.LoadRequest{Workspace: root, File: ".gitlab-ci.yml", Merged: true}
	result, err := (Frontend{}).Load(context.Background(), request)
	if err != nil || len(result.Diagnostics) > 0 || result.Merged == nil || len(result.Sources) != 2 || result.Workflow.Len() != 0 {
		t.Fatalf("merged source = %+v, %v", result, err)
	}
	content := result.Merged.Content
	if result.Merged.MediaType != "application/yaml" || strings.Contains(content, "include:") ||
		strings.Contains(content, "!reference") || strings.Contains(content, "$[[") || strings.Contains(content, "nodra:matrix") ||
		!strings.Contains(content, "build:") || !strings.Contains(content, "echo shared") ||
		strings.Index(content, "ZONE:") > strings.Index(content, "ARCH:") {
		t.Fatalf("merged YAML:\n%s", content)
	}
	var parsed map[string]any
	if err := yaml.Unmarshal([]byte(content), &parsed); err != nil || parsed["build"] == nil {
		t.Fatalf("merged YAML cannot be read: %v", err)
	}
}
