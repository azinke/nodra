package gitlab_test

import (
	"context"
	"errors"
	"fmt"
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

func canonicalPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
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
	if job.Action.Path != "/bin/bash" || job.Action.UseImageShell {
		t.Fatalf("shell path = %q, image auto-detection = %t; want explicit /bin/bash", job.Action.Path, job.Action.UseImageShell)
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

func TestLoadConfiguresMaximumInputCount(t *testing.T) {
	root := t.TempDir()
	var config strings.Builder
	config.WriteString("spec:\n  inputs:\n")
	for i := 0; i <= 512; i++ {
		fmt.Fprintf(&config, "    input_%03d: {default: value}\n", i)
	}
	config.WriteString("---\njob:\n  script: echo $[[ inputs.input_000 ]]\n")
	write(t, root, ".gitlab-ci.yml", config.String())

	request := engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root, Offline: true}
	defaultResult, err := (frontend.Frontend{}).Load(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if len(defaultResult.Diagnostics) != 1 || !strings.Contains(defaultResult.Diagnostics[0].Message, "maximum of 512") {
		t.Fatalf("default input limit diagnostics = %#v", defaultResult.Diagnostics)
	}

	configuredResult, err := (frontend.Frontend{MaxInputs: 513}).Load(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if len(configuredResult.Diagnostics) != 0 {
		t.Fatalf("configured input limit diagnostics = %#v", configuredResult.Diagnostics)
	}
}

func extendsChain(links int) string {
	var config strings.Builder
	config.WriteString(".base: {script: echo ok}\n")
	parent := ".base"
	for i := 1; i < links; i++ {
		name := fmt.Sprintf(".parent_%d", i)
		fmt.Fprintf(&config, "%s: {extends: %s}\n", name, parent)
		parent = name
	}
	fmt.Fprintf(&config, "job: {extends: %s}\n", parent)
	return config.String()
}

func TestLoadExtendsDepthLimit(t *testing.T) {
	root := t.TempDir()
	request := engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root, Offline: true}
	for _, test := range []struct {
		name         string
		links, limit int
		wantErr      string
	}{
		{"default boundary", 32, 0, ""},
		{"default exceeded", 33, 0, "exceeds extends depth 32"},
		{"configured boundary", 3, 3, ""},
		{"configured exceeded", 4, 3, "exceeds extends depth 3"},
		{"raised limit", 33, 33, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			write(t, root, ".gitlab-ci.yml", extendsChain(test.links))
			result, err := (frontend.Frontend{MaxExtendsDepth: test.limit}).Load(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			if test.wantErr == "" {
				if len(result.Diagnostics) != 0 {
					t.Fatalf("unexpected diagnostics: %#v", result.Diagnostics)
				}
			} else if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, test.wantErr) ||
				!strings.Contains(result.Diagnostics[0].Message, "gitlab.max_extends_depth") {
				t.Fatalf("expected actionable depth error, got %#v", result.Diagnostics)
			}
		})
	}
}

func TestLoadSourceFileLimit(t *testing.T) {
	root := t.TempDir()
	write(t, root, "shared.yml", "job: {script: echo ok}\n")
	request := engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root, Offline: true}
	for _, test := range []struct {
		name     string
		includes int
		limit    int
		wantErr  string
	}{
		{"default boundary", 511, 0, ""},
		{"default exceeded", 512, 0, "exceeds 512 source files"},
		{"configured boundary", 2, 3, ""},
		{"configured exceeded", 3, 3, "exceeds 3 source files"},
		{"raised limit", 512, 513, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			write(t, root, ".gitlab-ci.yml", "include:\n"+strings.Repeat("  - shared.yml\n", test.includes))
			result, err := (frontend.Frontend{MaxSourceFiles: test.limit}).Load(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			if test.wantErr == "" {
				if len(result.Diagnostics) != 0 {
					t.Fatalf("unexpected diagnostics: %#v", result.Diagnostics)
				}
			} else if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, test.wantErr) ||
				!strings.Contains(result.Diagnostics[0].Message, "gitlab.max_source_files") {
				t.Fatalf("expected actionable limit error, got %#v", result.Diagnostics)
			}
		})
	}
}

func TestLoadSourceFileLimitCountsGlobAndInputIncludes(t *testing.T) {
	root := t.TempDir()
	write(t, root, "includes/one.yml", ".one: {script: echo one}\n")
	write(t, root, "includes/two.yml", ".two: {script: echo two}\n")
	write(t, root, "inputs.yml", "inputs:\n  value: {default: ok}\n")
	write(t, root, ".gitlab-ci.yml", `spec:
  include:
    - local: inputs.yml
---
include: includes/*.yml
job: {script: echo ok}
`)
	request := engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root, Offline: true}
	for _, limit := range []int{3, 4} {
		result, err := (frontend.Frontend{MaxSourceFiles: limit}).Load(context.Background(), request)
		if err != nil {
			t.Fatal(err)
		}
		if limit == 3 {
			if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, "exceeds 3 source files") {
				t.Fatalf("limit %d diagnostics=%#v", limit, result.Diagnostics)
			}
		} else if len(result.Diagnostics) != 0 {
			t.Fatalf("limit %d diagnostics=%#v", limit, result.Diagnostics)
		}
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
	if compile.Action.Path != "bash" || !compile.Action.UseImageShell ||
		compile.Action.Image != "alpine:3.20" || compile.Action.Env["PIPELINE"] != "selected" ||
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

func TestLoadRespectsScriptDefaultInheritance(t *testing.T) {
	for _, defaults := range []struct {
		name string
		yaml string
	}{
		{"default", "default:\n  before_script: [echo default-before]\n  after_script: [echo default-after]\n"},
		{"top-level", "before_script: [echo default-before]\nafter_script: [echo default-after]\n"},
	} {
		t.Run(defaults.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", defaults.yaml+`
.common:
  script: echo main
normal:
  extends: .common
without_defaults:
  extends: .common
  inherit:
    default: false
without_any:
  extends: .common
  inherit: false
only_before:
  extends: .common
  inherit:
    default: [before_script]
only_after:
  extends: .common
  inherit:
    default: [after_script]
own_hooks:
  extends: .common
  inherit:
    default: false
  before_script: [echo own-before]
  after_script: [echo own-after]
empty_hooks:
  extends: .common
  before_script: []
  after_script: []
`)
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 0 {
				t.Fatal(result.Diagnostics)
			}
			for _, test := range []struct {
				name   string
				before string
				after  string
			}{
				{"normal", "echo default-before", "echo default-after"},
				{"without_defaults", "", ""},
				{"without_any", "", ""},
				{"only_before", "echo default-before", ""},
				{"only_after", "", "echo default-after"},
				{"own_hooks", "echo own-before", "echo own-after"},
				{"empty_hooks", "", ""},
			} {
				job, ok := result.Workflow.Job(test.name)
				if !ok {
					t.Errorf("job %q missing", test.name)
					continue
				}
				args := strings.Join(job.Action.Args, " ")
				for _, hook := range []string{"echo default-before", "echo default-after", "echo own-before", "echo own-after"} {
					if got, want := strings.Contains(args, hook), hook == test.before || hook == test.after; got != want {
						t.Errorf("%s: hook %q present = %t, want %t; args = %#v", test.name, hook, got, want, job.Action.Args)
					}
				}
				if !strings.Contains(args, "echo main") {
					t.Errorf("%s: missing main script: %#v", test.name, job.Action.Args)
				}
			}
		})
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

func TestSkippedJobsPassStageOrderButNotNeeds(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages: [build, test]
build: {stage: build, script: ':'}
success: {stage: test, script: ':'}
manual: {stage: test, when: manual, script: ':'}
delayed: {stage: test, when: delayed, start_in: 1s, script: ':'}
always: {stage: test, when: always, script: ':'}
needs: {stage: test, needs: [build], script: ':'}
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	for name, want := range map[string]workflow.Condition{
		"success": workflow.OnSuccessOrSkipped, "manual": workflow.OnSuccessOrSkipped, "delayed": workflow.OnSuccessOrSkipped,
		"always": workflow.Always, "needs": workflow.OnSuccess,
	} {
		job, _ := result.Workflow.Job(name)
		if len(job.Dependencies) != 1 || job.Dependencies[0].Condition != want {
			t.Errorf("%s dependencies = %#v, want condition %q", name, job.Dependencies, want)
		}
	}
}

func TestFailureJobsWithoutEarlierJobsAreSkipped(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages: [build, test]
first: {stage: build, when: on_failure, script: ':'}
detached: {stage: test, when: on_failure, needs: [], script: ':'}
optional: {stage: test, when: on_failure, needs: [{job: absent, optional: true}], script: ':'}
recover: {stage: test, when: on_failure, script: ':'}
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	for name, skipped := range map[string]bool{"first": true, "detached": true, "optional": true, "recover": false} {
		job, ok := result.Workflow.Job(name)
		if !ok || (job.SkipReason != "") != skipped {
			t.Errorf("%s = %#v, want skipped %t", name, job, skipped)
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
  unsupported_keyword: true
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

func TestClassifiesGitLabKeywordsByConfigLevel(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		code        string
		requirement string
	}{
		{
			name: "spec must use a supported separated header",
			yaml: "spec: {component: [name]}\njob:\n  script: echo x\n",
			code: "gitlab.config.invalid",
		},
		{
			name: "other multiple documents remain invalid",
			yaml: "first:\n  script: echo x\n---\nsecond:\n  script: echo y\n",
			code: "gitlab.config.invalid",
		},
		{
			name:        "dast configuration job keyword",
			yaml:        "job:\n  dast_configuration: {site_profile: staging}\n  script: echo x\n",
			code:        "gitlab.keyword.unavailable",
			requirement: "dast_configuration",
		},
		{
			name: "malformed dast configuration job keyword",
			yaml: "job:\n  dast_configuration: {}\n  script: echo x\n",
			code: "gitlab.job.invalid",
		},
		{
			name: "invalid inputs job keyword",
			yaml: "job:\n  inputs: 42\n  script: echo x\n",
			code: "gitlab.inputs.invalid",
		},
		{
			name: "publish outside pages job",
			yaml: "job:\n  publish: public\n  script: echo x\n",
			code: "gitlab.pages.ignored",
		},
		{
			name: "malformed publish job keyword",
			yaml: "job:\n  publish: {}\n  script: echo x\n",
			code: "gitlab.job.invalid",
		},
		{
			name: "scheduling type is not a job keyword",
			yaml: "job:\n  scheduling_type: queued\n  script: echo x\n",
			code: "gitlab.keyword.unknown",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", test.yaml)
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != test.code {
				t.Fatalf("diagnostics = %#v, want one %s diagnostic", result.Diagnostics, test.code)
			}
			if test.requirement != "" {
				assertUnavailableKeywordIsBlocked(t, result, "job", test.requirement)
			} else if result.Diagnostics[0].Severity != workflow.SeverityError && !strings.HasPrefix(test.code, "gitlab.pages.") {
				t.Fatalf("invalid keyword must retain error severity: %#v", result.Diagnostics)
			}
		})
	}
}

func TestTopLevelSpecialPagesJob(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "pages:\n  script: echo x\n")
	result := load(t, root, ".gitlab-ci.yml")
	job, exists := result.Workflow.Job("pages")
	if len(result.Diagnostics) != 0 || !exists || job.Pages == nil || job.Pages.Publish != "public" || len(job.Requirements) != 0 {
		t.Fatalf("pages job was not lowered: %#v %#v", result.Diagnostics, job)
	}
	runner, err := engine.New(engine.Options{Backends: map[string]engine.Backend{"test": &keywordCapabilityBackend{}}})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), engine.PlanRequest{Workflow: result.Workflow, Backend: "test"})
	disabled := false
	for _, diagnostic := range planned.Diagnostics {
		disabled = disabled || diagnostic.Code == "plan.pages.disabled" &&
			diagnostic.Severity == workflow.SeverityWarning && diagnostic.JobID == "pages"
	}
	if err != nil || planned.Plan == nil || !disabled {
		t.Fatalf("pages without opt-in must plan with a warning: %#v error=%v", planned.Diagnostics, err)
	}
}

type keywordCapabilityBackend struct {
	executions int
}

func (*keywordCapabilityBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (backend *keywordCapabilityBackend) Execute(context.Context, engine.JobInvocation, engine.JobOutput) (engine.JobResult, error) {
	backend.executions++
	return engine.JobResult{}, errors.New("unavailable GitLab capability must not execute")
}

func assertUnavailableKeywordIsBlocked(t *testing.T, result engine.LoadResult, jobID, requirement string) {
	t.Helper()
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.keyword.unavailable" ||
		result.Diagnostics[0].Severity != workflow.SeverityWarning || result.Diagnostics[0].JobID != jobID ||
		!strings.Contains(result.Diagnostics[0].Message, requirement) || !strings.Contains(result.Diagnostics[0].Message, "cannot run") {
		t.Fatalf("missing actionable unavailable-keyword warning: %#v", result.Diagnostics)
	}
	job, exists := result.Workflow.Job(jobID)
	if !exists || len(job.Requirements) != 1 || job.Requirements[0] != requirement {
		t.Fatalf("job must retain unavailable capability %q: %#v", requirement, job)
	}
	backend := &keywordCapabilityBackend{}
	runner, err := engine.New(engine.Options{Backends: map[string]engine.Backend{"test": backend}})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), engine.PlanRequest{Workflow: result.Workflow, Backend: "test"})
	if err != nil || planned.Plan == nil {
		t.Fatalf("unavailable keyword prevented planning: %#v error=%v", planned, err)
	}
	found := false
	for _, diagnostic := range planned.Diagnostics {
		if diagnostic.Code == "plan.capability.unavailable" && diagnostic.Severity == workflow.SeverityWarning &&
			diagnostic.JobID == jobID && strings.Contains(diagnostic.Message, requirement) {
			found = true
		}
	}
	run, err := runner.Run(context.Background(), planned.Plan, engine.RunOptions{})
	if err != nil || !found || backend.executions != 0 || run.Outcome != engine.OutcomeIncomplete || run.Jobs[0].Status != engine.StatusBlocked {
		t.Fatalf("capability gate failed: diagnostics=%#v run=%#v error=%v executions=%d", planned.Diagnostics, run, err, backend.executions)
	}
}

func TestAllowsJobsNamedNonReservedJobKeywords(t *testing.T) {
	for _, name := range []string{"environment", "parallel", "description", "dast_configuration", "inputs", "publish", "retry", "timeout"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", name+":\n  script: echo ok\n")
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 0 {
				t.Fatalf("load diagnostics: %#v", result.Diagnostics)
			}
			if _, ok := result.Workflow.Job(name); !ok {
				t.Fatalf("job named %q was not retained", name)
			}
		})
	}
}

func TestSchemaAnnotationAndReferenceTagHandling(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "$schema: https://example.test/ci.json\njob:\n  script: echo ok\n")
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("valid $schema annotation diagnostics: %#v", result.Diagnostics)
	}

	write(t, root, ".gitlab-ci.yml", "$schema: {}\njob:\n  script: echo ok\n")
	result = load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.schema.invalid" {
		t.Fatalf("invalid $schema diagnostics: %#v", result.Diagnostics)
	}

	write(t, root, ".gitlab-ci.yml", ".base:\n  script: [echo, ok]\njob:\n  script: !reference [.base, script]\n")
	result = load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("!reference tag diagnostics: %#v", result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok || !strings.Contains(strings.Join(job.Action.Args, " "), "echo\nok") {
		t.Fatalf("!reference script was not expanded: %#v", job.Action)
	}

	for _, test := range []struct {
		tag     string
		message string
	}{
		{tag: "!unsupported-tag", message: "!unsupported-tag"},
		{tag: "!<tag:example.org,2026:custom>", message: "tag:example.org,2026:custom"},
		{tag: "!!value", message: "!!value"},
		{tag: "!!yaml", message: "!!yaml"},
	} {
		t.Run(test.tag, func(t *testing.T) {
			write(t, root, ".gitlab-ci.yml", "job:\n  script: "+test.tag+" [echo, ok]\n")
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.config.invalid" ||
				!strings.Contains(result.Diagnostics[0].Message, test.message) {
				t.Fatalf("unknown YAML tag diagnostics: %#v", result.Diagnostics)
			}
		})
	}

	write(t, root, ".gitlab-ci.yml", "job:\n  script: !!str echo ok\n")
	result = load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("standard YAML tag diagnostics: %#v", result.Diagnostics)
	}
}

func TestDefaultVariablesAndTopLevelRetryTimeoutExtensions(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `default:
  variables:
    FROM_DEFAULT: "yes"
retry: 0
timeout: 30s
job:
  script: echo "$FROM_DEFAULT"
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok || job.Retries != 0 || job.Action.Timeout.String() != "30s" || job.Action.Env["FROM_DEFAULT"] != "yes" {
		t.Fatalf("default/extension result = %#v, want retry 0, timeout 30s, and default variable", job)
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
	if len(job.Action.Args) != 3 || job.Action.Args[0] != "-e" || job.Action.Args[1] != "-c" ||
		!strings.HasSuffix(job.Action.Args[2], "echo root") ||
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

func TestWorkspaceRootLocalIncludes(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `include:
  - local: /.ci/parent.yml
  - local: /jobs/*.yml
`)
	write(t, root, ".ci/parent.yml", "include: /.ci/nested.yml\nparent: {script: echo parent}\n")
	write(t, root, ".ci/nested.yml", "nested: {script: echo nested}\n")
	write(t, root, "jobs/a.yml", "glob_a: {script: echo a}\n")
	write(t, root, "jobs/b.yml", "glob_b: {script: echo b}\n")

	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	for _, name := range []string{"parent", "nested", "glob_a", "glob_b"} {
		if _, ok := result.Workflow.Job(name); !ok {
			t.Errorf("job %q missing", name)
		}
	}
	if len(result.Sources) != 5 {
		t.Fatalf("source manifest = %#v, want root and four included files", result.Sources)
	}
}

func TestWorkspaceRootLocalIncludesRejectInvalidPaths(t *testing.T) {
	for _, local := range []string{"/", "//.ci/job.yml", "/../outside.yml", "/../*.yml"} {
		t.Run(local, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", fmt.Sprintf("include: {local: %q}\n", local))
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.config.invalid" {
				t.Fatalf("invalid include %q diagnostics: %#v", local, result.Diagnostics)
			}
		})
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

func TestMatrixJobExpansion(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages:
  - test

matrix-job:
  stage: test
  script:
    - echo "Running on $ruby $os"
  parallel:
    matrix:
      - ruby: ["2.7", "3.0"]
        os: ["linux", "macos"]
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}

	// Should have 4 jobs: 2 ruby versions * 2 os values
	jobs := result.Workflow.Jobs()
	if len(jobs) != 4 {
		t.Fatalf("expected 4 expanded jobs, got %d", len(jobs))
	}

	// Check each job has the right CI_NODE_* and CI_MATRIX_* variables
	seenCombinations := make(map[string]bool)
	for i, job := range jobs {
		// Job ID should contain matrix suffix
		if !strings.Contains(job.ID, "[") {
			t.Fatalf("job %d has ID %q without matrix suffix", i, job.ID)
		}

		// Check CI_NODE_* variables
		ciNodeIndex := job.Action.Env["CI_NODE_INDEX"]
		ciNodeTotal := job.Action.Env["CI_NODE_TOTAL"]
		if ciNodeTotal != "4" {
			t.Fatalf("job %q: CI_NODE_TOTAL = %q, want 4", job.ID, ciNodeTotal)
		}
		if ciNodeIndex == "" {
			t.Fatalf("job %q: CI_NODE_INDEX missing", job.ID)
		}

		rubyVal := job.Action.Env["ruby"]
		osVal := job.Action.Env["os"]
		if rubyVal == "" || osVal == "" {
			t.Fatalf("job %q: missing matrix variables (ruby=%q os=%q)", job.ID, rubyVal, osVal)
		}
		if want := fmt.Sprintf("matrix-job: [%s, %s]", rubyVal, osVal); job.ID != want {
			t.Errorf("job ID = %q, want %q", job.ID, want)
		}
		if job.Action.Env["CI_JOB_NAME"] != job.ID {
			t.Errorf("job %q: CI_JOB_NAME = %q", job.ID, job.Action.Env["CI_JOB_NAME"])
		}
		if job.Action.Env["CI_MATRIX_RUBY"] != rubyVal || job.Action.Env["CI_MATRIX_OS"] != osVal {
			t.Errorf("job %q: matrix aliases differ from named variables", job.ID)
		}

		combination := rubyVal + "_" + osVal
		seenCombinations[combination] = true
	}

	// Verify all combinations are present
	expectedCombinations := []string{"2.7_linux", "2.7_macos", "3.0_linux", "3.0_macos"}
	for _, combo := range expectedCombinations {
		if !seenCombinations[combo] {
			t.Errorf("missing combination: %s", combo)
		}
	}
}

func TestMatrixJobWithNeeds(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages:
  - build
  - test

build:
  stage: build
  script: echo "Building"
  parallel:
    matrix:
      - ruby: ["2.7", "3.0"]

test-matrix:
  stage: test
  script: echo "Testing"
  needs:
    - build
  parallel:
    matrix:
      - os: ["linux", "macos"]
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}

	jobs := result.Workflow.Jobs()
	// Should have 2 build jobs (2 rubies) + 2 test jobs (2 os)
	// test-matrix needs build, so each test-matrix job needs all build jobs
	if len(jobs) != 4 {
		t.Fatalf("expected 4 total jobs (2 build + 2 test), got %d", len(jobs))
	}

	// Find test-matrix jobs and check their dependencies
	for _, job := range jobs {
		if strings.HasPrefix(job.ID, "test-matrix") {
			// Should depend on build jobs
			if len(job.Dependencies) == 0 {
				t.Errorf("test-matrix job %q has no dependencies", job.ID)
			}
			// Should depend on all build jobs (non-matrix needs include all expanded jobs)
			for _, dep := range job.Dependencies {
				if !strings.HasPrefix(dep.JobID, "build") {
					t.Errorf("test-matrix job %q has unexpected dependency %q", job.ID, dep.JobID)
				}
			}
		}
	}
}

func TestMatrixJobVariableExpansion(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages:
  - test

matrix-job:
  stage: test
  script: echo $COMBINED
  variables:
    COMBINED: "ruby=$ruby os=$os"
  parallel:
    matrix:
      - ruby: ["2.7"]
        os: ["linux"]
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}

	jobs := result.Workflow.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(jobs))
	}

	job := jobs[0]
	combined := job.Action.Env["COMBINED"]
	if combined != "ruby=2.7 os=linux" {
		t.Fatalf("COMBINED variable not properly expanded: %q", combined)
	}
}

func TestParallelJobDependencies(t *testing.T) {
	for _, test := range []struct {
		name     string
		parallel string
		need     string
		want     []string
	}{
		{"matrix fan-in", "{matrix: [{COMPONENT: [api, worker], MODE: [fast, full]}]}", "build",
			[]string{"build: [api, fast]", "build: [api, full]", "build: [worker, fast]", "build: [worker, full]"}},
		{"numbered fan-in", "3", "build", []string{"build 1/3", "build 2/3", "build 3/3"}},
		{"exact matrix name", "{matrix: [{COMPONENT: [api, worker]}]}", "build: [api]", []string{"build: [api]"}},
		{"exact numbered name", "2", "build 2/2", []string{"build 2/2"}},
		{"legacy selector", "{matrix: [{COMPONENT: [api, worker]}]}", "build[COMPONENT-api]", []string{"build: [api]"}},
		{"single matrix selector", "{matrix: [{COMPONENT: api}]}", "build[COMPONENT-api]", []string{"build: [api]"}},
		{"declared axis order", "{matrix: [{MODE: [fast], COMPONENT: [api]}]}", "build", []string{"build: [fast, api]"}},
		{"entries expand independently", "{matrix: [{PROVIDER: aws, STACK: [one, two]}, {PROVIDER: gcp}]}", "build",
			[]string{"build: [aws, one]", "build: [aws, two]", "build: [gcp]"}},
		{"exact name in declared order", "{matrix: [{MODE: [fast, full], COMPONENT: api}]}", "build: [full, api]", []string{"build: [full, api]"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", fmt.Sprintf(`stages: [build, test]
build:
  stage: build
  parallel: %s
  script: echo build
  needs: []
verify:
  stage: test
  script: echo verify
  needs: [%q]
`, test.parallel, test.need))
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 0 {
				t.Fatal(result.Diagnostics)
			}
			job, ok := result.Workflow.Job("verify")
			if !ok || len(job.Dependencies) != len(test.want) {
				t.Fatalf("verify dependencies = %#v, want %v", job.Dependencies, test.want)
			}
			for i, want := range test.want {
				if job.Dependencies[i].JobID != want {
					t.Errorf("dependency %d = %q, want %q", i, job.Dependencies[i].JobID, want)
				}
			}
			for _, job := range result.Workflow.Jobs() {
				if job.ID != "verify" && len(job.Dependencies) != 0 {
					t.Errorf("expanded job %q did not retain needs: []", job.ID)
				}
			}
		})
	}
}

func TestParallelExactNeedOnExcludedInstance(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages: [build, test]
build:
  stage: build
  parallel: {matrix: [{COMPONENT: [api, worker]}]}
  script: echo build
  rules:
    - if: $COMPONENT == "worker"
verify:
  stage: test
  script: echo verify
  needs: ["build: [api]"]
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.needs.excluded" {
		t.Fatalf("diagnostics = %#v, want gitlab.needs.excluded", result.Diagnostics)
	}
}

func TestMatrixVariablePrecedence(t *testing.T) {
	// Matrix variables should not be overridable by job variables
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages:
  - test

matrix-job:
  stage: test
  script: echo $CI_NODE_INDEX
  variables:
    CI_NODE_INDEX: "job-override"
    ruby: "job-override"
  parallel:
    matrix:
      - ruby: ["2.7"]
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}

	jobs := result.Workflow.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(jobs))
	}

	job := jobs[0]
	// CI_NODE_INDEX should be "1" (matrix value), not "job-override" (job value)
	nodeIndex := job.Action.Env["CI_NODE_INDEX"]
	if nodeIndex != "1" {
		t.Fatalf("CI_NODE_INDEX should be matrix value '1', got %q", nodeIndex)
	}
	if jobs[0].Action.Env["ruby"] != "2.7" {
		t.Fatalf("ruby should be matrix value '2.7', got %q", jobs[0].Action.Env["ruby"])
	}
}

func TestNumericParallelExpansion(t *testing.T) {
	// Numeric parallel should expand to N identical jobs with CI_NODE_* variables
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages:
  - test

test-job:
  stage: test
  script: echo "Job $CI_NODE_INDEX of $CI_NODE_TOTAL"
  parallel: 3
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}

	jobs := result.Workflow.Jobs()
	if len(jobs) != 3 {
		t.Fatalf("expected 3 jobs, got %d", len(jobs))
	}

	// Check job IDs and CI_NODE_* variables
	expectedSuffixes := []string{" 1/3", " 2/3", " 3/3"}
	for i, job := range jobs {
		expectedID := "test-job" + expectedSuffixes[i]
		if job.ID != expectedID {
			t.Errorf("job %d ID = %q, want %q", i, job.ID, expectedID)
		}

		// Check CI_NODE_INDEX and CI_NODE_TOTAL
		nodeIndex := job.Action.Env["CI_NODE_INDEX"]
		if nodeIndex != fmt.Sprintf("%d", i+1) {
			t.Errorf("job %d CI_NODE_INDEX = %q, want %q", i, nodeIndex, fmt.Sprintf("%d", i+1))
		}

		nodeTotal := job.Action.Env["CI_NODE_TOTAL"]
		if nodeTotal != "3" {
			t.Errorf("job %d CI_NODE_TOTAL = %q, want %q", i, nodeTotal, "3")
		}

		// Numeric parallel should NOT set CI_MATRIX_* variables
		for key := range job.Action.Env {
			if strings.HasPrefix(key, "CI_MATRIX_") {
				t.Errorf("job %d has unexpected %s", i, key)
			}
		}
	}
}

func TestNumericParallelWithNeeds(t *testing.T) {
	// Numeric parallel jobs can be used as normal jobs in the DAG
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages:
  - test

test-job:
  stage: test
  script: echo "Running"
  parallel: 2
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}

	jobs := result.Workflow.Jobs()
	if len(jobs) != 2 {
		t.Fatalf("expected 2 jobs, got %d", len(jobs))
	}

	// Both expanded jobs should be in the workflow
	ids := make(map[string]bool)
	for _, job := range jobs {
		ids[job.ID] = true
	}

	if !ids["test-job 1/2"] {
		t.Errorf("missing test-job 1/2")
	}
	if !ids["test-job 2/2"] {
		t.Errorf("missing test-job 2/2")
	}
}

func TestNeedsParallelMatrix(t *testing.T) {
	const build = `stages: [build, test]
build:
  stage: build
  script: echo build
  parallel:
    matrix:
      - PLATFORM: [linux, macos]
        VERSION: ["16", "18"]
`
	for _, test := range []struct {
		name  string
		needs string
		want  map[string][]string
	}{
		{"static values", `[{job: build, parallel: {matrix: [{PLATFORM: linux, VERSION: ["16", "18"]}]}}]`, map[string][]string{
			"verify: [linux]": {"build: [linux, 16]", "build: [linux, 18]"},
			"verify: [macos]": {"build: [linux, 16]", "build: [linux, 18]"},
		}},
		{"matrix expression subset", `[{job: build, parallel: {matrix: [{PLATFORM: ['$[[ matrix.PLATFORM ]]'], VERSION: ["18"]}]}}]`, map[string][]string{
			"verify: [linux]": {"build: [linux, 18]"},
			"verify: [macos]": {"build: [macos, 18]"},
		}},
		{"anchored need", `[*need]`, map[string][]string{
			"verify: [linux]": {"build: [linux, 16]"},
			"verify: [macos]": {"build: [macos, 16]"},
		}},
		{"referenced needs", `!reference [.shared, needs]`, map[string][]string{
			"verify: [linux]": {"build: [linux, 16]"},
			"verify: [macos]": {"build: [macos, 16]"},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", build+`.shared:
  need: &need
    job: build
    parallel:
      matrix:
        - PLATFORM: ['$[[ matrix.PLATFORM ]]']
          VERSION: ["16"]
  needs: [*need]
verify:
  stage: test
  script: echo verify
  parallel:
    matrix:
      - PLATFORM: [linux, macos]
  needs: `+test.needs+"\n")
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 0 {
				t.Fatal(result.Diagnostics)
			}
			for id, want := range test.want {
				job, ok := result.Workflow.Job(id)
				if !ok || len(job.Dependencies) != len(want) {
					t.Fatalf("%s dependencies = %#v, want %v", id, job.Dependencies, want)
				}
				for i := range want {
					if job.Dependencies[i].JobID != want[i] {
						t.Errorf("%s dependency %d = %q, want %q", id, i, job.Dependencies[i].JobID, want[i])
					}
				}
			}
		})
	}
}

func TestNeedsParallelMatrixOptionalStillValidatesAxisOrder(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages: [build, test]
build:
  stage: build
  script: echo build
  parallel:
    matrix:
      - OS: [same]
        ARCH: [same]
test:
  stage: test
  script: echo test
  needs:
    - job: build
      optional: true
      parallel:
        matrix:
          - ARCH: [same]
            OS: [same]
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) == 0 || !strings.Contains(result.Diagnostics[0].Message, "names and order") {
		t.Fatalf("diagnostics = %v, want matrix axis order error", result.Diagnostics)
	}
}

func TestNeedsParallelMatrixUnquotedIntegerValues(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages: [build, test]
build:
  stage: build
  script: echo build
  parallel:
    matrix:
      - VERSION: [16, 18]
test:
  stage: test
  script: echo test
  needs:
    - job: build
      parallel:
        matrix:
          - VERSION: [18]
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, ok := result.Workflow.Job("test")
	if !ok || len(job.Dependencies) != 1 || job.Dependencies[0].JobID != "build: [18]" {
		t.Fatalf("test dependencies = %#v, want build: [18]", job.Dependencies)
	}
}

func TestMatrixExpressionErrors(t *testing.T) {
	for _, test := range []struct {
		name string
		job  string
		want string
	}{
		{"outside needs:parallel:matrix", `  parallel: {matrix: [{ruby: ["2.7"]}]}
  needs: ['$[[ matrix.ruby ]]']`, "only supported in needs:parallel:matrix"},
		{"in variables", `  parallel: {matrix: [{ruby: ["2.7"]}]}
  variables: {RUBY: '$[[ matrix.ruby ]]'}`, "only supported in needs:parallel:matrix"},
		{"job without matrix", `  needs: [{job: build, parallel: {matrix: [{ruby: ['$[[ matrix.ruby ]]']}]}}]`, "requires the job to use parallel:matrix"},
		{"unknown identifier", `  parallel: {matrix: [{os: [linux]}]}
  needs: [{job: build, parallel: {matrix: [{ruby: ['$[[ matrix.ruby ]]']}]}}]`, "not defined in the job's parallel:matrix"},
		{"missing combination", `  needs: [{job: build, parallel: {matrix: [{ruby: ["3.3"]}]}}]`, "needed job \"build: [3.3]\" does not exist"},
		{"optional need still validates expressions", `  needs: [{job: absent, optional: true, parallel: {matrix: [{X: ['$[[ matrix.X ]]']}]}}]`, "requires the job to use parallel:matrix"},
		{"numeric parallel producer", `  needs: [{job: numbered, parallel: {matrix: [{"": "0"}]}}]
numbered:
  stage: build
  script: echo numbered
  parallel: 2`, "requires needed job \"numbered\" to use parallel:matrix"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", `stages: [build, test]
build:
  stage: build
  script: echo build
  parallel:
    matrix:
      - ruby: ["2.7", "3.0"]
test:
  stage: test
  script: echo test
`+test.job+"\n")
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) == 0 || !strings.Contains(result.Diagnostics[0].Message, test.want) {
				t.Fatalf("diagnostics = %v, want %q", result.Diagnostics, test.want)
			}
		})
	}
}
