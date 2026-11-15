package gitlab_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	frontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/workflow"
)

func load(t *testing.T, root, name string) engine.LoadResult {
	t.Helper()
	return loadWithVariables(t, root, name, nil)
}

func loadWithVariables(t *testing.T, root, name string, variables map[string]string) engine.LoadResult {
	t.Helper()
	return loadWithShell(t, root, name, variables, "")
}

func loadWithShell(t *testing.T, root, name string, variables map[string]string, shell string) engine.LoadResult {
	t.Helper()
	result, err := (frontend.Frontend{Shell: shell}).Load(context.Background(), engine.LoadRequest{
		File: name, Workspace: root, Offline: true, Variables: variables,
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func write(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadUsesConfiguredShellForScriptsAndAfterScript(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `job:
  script: echo "${BASH_VERSION}"
  after_script: echo cleanup
`)
	result := loadWithShell(t, root, ".gitlab-ci.yml", nil, "/bin/bash")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok {
		t.Fatal("job missing")
	}
	if job.Action.Path != "/bin/bash" {
		t.Fatalf("shell path = %q, want /bin/bash", job.Action.Path)
	}
	args := strings.Join(job.Action.Args, " ")
	if !strings.Contains(args, "'/bin/bash' -e -c") || !strings.Contains(args, "echo \"${BASH_VERSION}\"") ||
		!strings.Contains(args, "echo cleanup") {
		t.Fatalf("configured shell not used for scripts: %#v", job.Action.Args)
	}
}

func TestLoadRejectsInvalidConfiguredShell(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "job:\n  script: echo ok\n")
	result := loadWithShell(t, root, ".gitlab-ci.yml", nil, " \t")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.shell.invalid" {
		t.Fatalf("load diagnostics = %#v, want gitlab.shell.invalid", result.Diagnostics)
	}
}

func TestLoadUsesSuppliedPipelineVariablesAndExpandsYamlVariables(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `variables:
  IMAGE_TAG: "$VERSION"
job:
  image: registry.example/app:$IMAGE_TAG
  script: echo "$IMAGE_TAG"
  rules:
    - if: '$CI_COMMIT_BRANCH == "main"'
`)
	result := loadWithVariables(t, root, ".gitlab-ci.yml", map[string]string{
		"CI_COMMIT_BRANCH": "main", "VERSION": "v1",
	})
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	job, _ := result.Workflow.Job("job")
	if job.Action.Image != "registry.example/app:v1" || job.Action.Env["IMAGE_TAG"] != "v1" {
		t.Fatalf("variable expansion = image %q env %#v", job.Action.Image, job.Action.Env)
	}
}

func TestLoadIncludesExtendsStagesVariablesRulesAndImage(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `include:
  - local: .ci/jobs.yml
stages: [build, test]
variables:
  BRANCH: main
  COMMON: from-root
default:
  before_script: ["echo prepare"]
workflow:
  rules:
    - if: '$BRANCH == "main"'
      variables:
        PIPELINE: selected
.base:
  image: alpine:3.20
  variables:
    COMMON: from-parent
  script: ["echo $COMMON"]
compile:
  extends: .base
  stage: build
  rules:
    - if: '$BRANCH == "main" && $COMMON =~ /parent/i'
      variables:
        JOB_ONLY: yes
verify:
  stage: test
  needs: [compile]
  script:
    - echo verify
  when: manual
`)
	write(t, root, ".ci/jobs.yml", `.included:
  script: echo included
`)

	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 || result.Workflow.Len() != 2 {
		t.Fatalf("load result: %#v", result)
	}
	if len(result.Sources) != 2 {
		t.Fatalf("sources = %#v, want main and include", result.Sources)
	}
	compile, ok := result.Workflow.Job("compile")
	if !ok {
		t.Fatal("compile job missing")
	}
	if compile.Action.Path != "sh" || compile.Action.Image != "alpine:3.20" || compile.Action.Env["PIPELINE"] != "selected" ||
		compile.Action.Env["COMMON"] != "from-parent" || compile.Action.Env["JOB_ONLY"] != "yes" {
		t.Fatalf("compile image/variables = %#v", compile.Action)
	}
	if !strings.Contains(strings.Join(compile.Action.Args, " "), "echo prepare\necho $COMMON") {
		t.Fatalf("before_script and script were not combined: %#v", compile.Action.Args)
	}
	verify, _ := result.Workflow.Job("verify")
	if !verify.Manual || !verify.AllowFailure || len(verify.Dependencies) != 1 ||
		verify.Dependencies[0].JobID != "compile" || verify.Dependencies[0].Condition != workflow.OnSuccess {
		t.Fatalf("verify policy/dependency = %#v", verify)
	}
}

func TestLoadAssignsExactStageGroupingMetadata(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages: ["Zulu-Stage", "Build+QA", "MiXeD.Stage"]
later:
  stage: MiXeD.Stage
  script: echo later
earlier:
  stage: Zulu-Stage
  script: echo earlier
middle:
  stage: Build+QA
  script: echo middle
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	for _, test := range []struct {
		job   string
		stage string
		order int
	}{
		{job: "later", stage: "MiXeD.Stage", order: 3},
		{job: "earlier", stage: "Zulu-Stage", order: 1},
		{job: "middle", stage: "Build+QA", order: 2},
	} {
		job, ok := result.Workflow.Job(test.job)
		if !ok || job.Group == nil || job.Group.Name != test.stage || job.Group.Order != test.order {
			t.Errorf("%s group = %#v, want name %q order %d", test.job, job.Group, test.stage, test.order)
		}
	}

	write(t, root, ".gitlab-ci.yml", "job:\n  script: echo default\n")
	result = load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("implicit-stage load diagnostics: %#v", result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok || job.Group == nil || job.Group.Name != "test" || job.Group.Order != 2 {
		t.Fatalf("implicit default stage group = %#v, want test at order 2", job.Group)
	}
}

func TestLoadLowersStageBarriersAndFailureAnyOf(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages: [build, test]
first:
  stage: build
  script: echo first
second:
  stage: build
  script: echo second
recover:
  stage: test
  when: on_failure
  script: echo recover
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	recoverJob, _ := result.Workflow.Job("recover")
	if len(recoverJob.Dependencies) != 2 {
		t.Fatalf("stage dependencies = %#v", recoverJob.Dependencies)
	}
	for _, dependency := range recoverJob.Dependencies {
		if dependency.Condition != workflow.OnFailure || !dependency.AnyOf {
			t.Fatalf("failure stage edge = %#v", dependency)
		}
	}
}

func TestRulesManualAllowFailurePrecedence(t *testing.T) {
	tests := []struct {
		name         string
		job          string
		allowFailure bool
		variables    map[string]string
	}{
		{
			name: "job value retained when rule has no value",
			job: `allow_failure: true
rules:
  - when: manual`,
			allowFailure: true,
		},
		{
			name: "rule value overrides job value",
			job: `allow_failure: true
rules:
  - when: manual
    allow_failure: false`,
			allowFailure: false,
		},
		{
			name: "manual rule default is blocking",
			job: `rules:
  - when: manual`,
			allowFailure: false,
		},
		{
			name: "explicit job value survives non-manual rule",
			job: `allow_failure: true
rules:
  - when: on_success`,
			allowFailure: true,
		},
		{
			name: "job-level manual default survives rules without when",
			job: `when: manual
rules:
  - if: '$CI_COMMIT_BRANCH == "main"'`,
			allowFailure: true,
			variables:    map[string]string{"CI_COMMIT_BRANCH": "main"},
		},
		{
			name: "rule-level manual default is blocking",
			job: `when: manual
rules:
  - when: manual`,
			allowFailure: false,
		},
		{
			name: "rule changing manual to on-success resets manual default",
			job: `when: manual
rules:
  - when: on_success`,
			allowFailure: false,
		},
		{
			name: "explicit job false survives manual rule",
			job: `allow_failure: false
rules:
  - when: manual`,
			allowFailure: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", "job:\n  script: echo x\n  "+strings.ReplaceAll(test.job, "\n", "\n  ")+"\n")
			result := loadWithVariables(t, root, ".gitlab-ci.yml", test.variables)
			if len(result.Diagnostics) != 0 {
				t.Fatalf("load diagnostics: %#v", result.Diagnostics)
			}
			job, _ := result.Workflow.Job("job")
			if job.AllowFailure != test.allowFailure {
				t.Fatalf("allow_failure = %t, want %t", job.AllowFailure, test.allowFailure)
			}
		})
	}
}

func TestSpecialStagesAreNormalizedAndEdgeOnlyPipelinesDoNotRun(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages: [build, .post, test, .pre]
prepare:
  stage: .pre
  script: echo prepare
build:
  stage: build
  script: echo build
test:
  stage: test
  script: echo test
cleanup:
  stage: .post
  script: echo cleanup
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	cleanup, _ := result.Workflow.Job("cleanup")
	hasTestDependency := false
	for _, dependency := range cleanup.Dependencies {
		if dependency.JobID == "test" {
			hasTestDependency = true
		}
	}
	if !hasTestDependency {
		t.Fatalf(".post did not follow normal stages: %#v", cleanup.Dependencies)
	}

	write(t, root, ".gitlab-ci.yml", `stages: [.post, .pre, build]
prepare:
  stage: .pre
  script: echo prepare
cleanup:
  stage: .post
  script: echo cleanup
`)
	result = load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.stages.edge_only" {
		t.Fatalf("edge-only pipeline result: %#v", result)
	}
}

func TestRejectsUnsupportedFeaturesAndMalformedYAMLAsDiagnostics(t *testing.T) {
	for name, content := range map[string]string{
		"unknown": `job:
  script: echo x
  cache: {}
`,
		"duplicate": `job:
  script: echo x
  script: echo y
`,
		"unsupported include": `include:
  remote: https://example.invalid/config.yml
job:
  script: echo x
`,
		"changes": `job:
  script: echo x
  rules:
    - changes: [src/**]
`,
		"implicit retry semantics": `job:
  script: echo x
  retry: 1
`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", content)
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) == 0 || result.Diagnostics[0].Severity != workflow.SeverityError {
				t.Fatalf("invalid config did not return an error diagnostic: %#v", result)
			}
		})
	}
}

func TestIncludeMergeOrderAndWorkspaceBoundary(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".ci/base.yml", `job:
  script: echo base
  variables:
    BASE: yes
`)
	write(t, root, ".gitlab-ci.yml", `include: .ci/base.yml
job:
  script: echo root
  variables:
    ROOT: yes
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	job, _ := result.Workflow.Job("job")
	if strings.Join(job.Action.Args, " ") != "-e -c echo root" ||
		job.Action.Env["BASE"] != "yes" || job.Action.Env["ROOT"] != "yes" {
		t.Fatalf("include merge result = %#v", job.Action)
	}

	outside := filepath.Join(t.TempDir(), "outside.yml")
	write(t, filepath.Dir(outside), filepath.Base(outside), "hidden:\n  script: echo no\n")
	write(t, root, ".gitlab-ci.yml", "include: ../"+filepath.Base(filepath.Dir(outside))+"/"+filepath.Base(outside)+"\n")
	result = load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) == 0 {
		t.Fatalf("workspace-escaping include was accepted: %#v", result)
	}
}

func TestLoadCancellationAndMissingFile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (frontend.Frontend{}).Load(ctx, engine.LoadRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation = %v", err)
	}

	_, err := (frontend.Frontend{}).Load(context.Background(), engine.LoadRequest{
		File: filepath.Join(t.TempDir(), "missing.yml"),
	})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing source error = %v", err)
	}
}

func TestLoadBoundsTotalSourceSize(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", strings.Repeat(" ", frontend.MaxSourceBytes+1))
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, "exceeds 8 MiB") {
		t.Fatalf("size limit diagnostic = %#v", result.Diagnostics)
	}
}
