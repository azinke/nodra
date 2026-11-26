package gitlab_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestImageEntrypointDefaultsAndOverrides(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `image:
  name: alpine:3.20
  entrypoint: [""]
image-info:
  script:
    - cat /etc/os-release
    - echo "running inside the configured image"
steps:
  run:
    - name: first
      script: echo first
custom:
  image:
    name: alpine:3.20
    entrypoint: ["/bin/sh", "-c"]
  script: echo custom
plain:
  image: alpine:3.20
  script: echo plain
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	for _, test := range []struct {
		id         string
		entrypoint []string
	}{
		{"image-info", []string{""}},
		{"steps", []string{""}},
		{"custom", []string{"/bin/sh", "-c"}},
		{"plain", nil},
	} {
		job, ok := result.Workflow.Job(test.id)
		if !ok || job.Action.Image != "alpine:3.20" || !reflect.DeepEqual(job.Action.ImageEntrypoint, test.entrypoint) {
			t.Errorf("%s: job = %#v", test.id, job)
		}
		if test.id == "steps" && (len(job.Steps) != 1 || !reflect.DeepEqual(job.Steps[0].Command.ImageEntrypoint, test.entrypoint)) {
			t.Errorf("step entrypoint = %#v", job.Steps)
		}
	}
}

func TestWorkflowNameAndDescription(t *testing.T) {
	for _, test := range []struct {
		name     string
		rules    string
		wantName string
	}{
		{name: "without rules", wantName: "Pipeline initial"},
		{name: "with rules", rules: "\n  rules:\n    - when: always\n      variables:\n        LABEL: selected", wantName: "Pipeline selected"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", "variables:\n  LABEL: initial\nworkflow:\n  name: ' Pipeline $LABEL '\n"+test.rules+"\njob:\n  description: 'Build $LABEL'\n  script: echo ok\n")
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 0 {
				t.Fatal(result.Diagnostics)
			}
			if result.Workflow.Name() != test.wantName {
				t.Fatalf("name = %q, want %q", result.Workflow.Name(), test.wantName)
			}
			job, _ := result.Workflow.Job("job")
			if job.Description != "Build $LABEL" {
				t.Fatalf("description = %q", job.Description)
			}
		})
	}
}

func TestMetadataAndNameSnapshots(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `variables:
  SELECT:
    value: one
    description: Choose one
    options: [one, two]
    expand: false
workflow:
  name: "$LONG"
job:
  script: echo ok
`)
	result := loadWithVariables(t, root, ".gitlab-ci.yml", map[string]string{"LONG": strings.Repeat("é", 300)})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	if result.Workflow.Name() != strings.Repeat("é", 255) {
		t.Fatalf("name not truncated on character boundaries: %q", result.Workflow.Name())
	}
	definitions := result.Workflow.Variables()
	if len(definitions) != 1 || definitions[0].Name != "SELECT" || definitions[0].Description != "Choose one" ||
		len(definitions[0].Options) != 2 || definitions[0].Expand == nil || *definitions[0].Expand {
		t.Fatalf("metadata = %#v", definitions)
	}
	definitions[0].Options[0] = "changed"
	*definitions[0].Expand = true
	again := result.Workflow.Variables()
	if again[0].Options[0] != "one" || *again[0].Expand {
		t.Fatal("workflow variable metadata was mutable")
	}
}

func TestRulesSeeRawVariablesAndNameDropsUnknownReferences(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `variables:
  ROOT: value
  REF: "$ROOT"
workflow:
  name: "test-$MISSING-$REF"
  rules:
    - if: '$REF == "$ROOT"'
job:
  variables:
    JOB_REF: "$ROOT"
  rules:
    - if: '$JOB_REF == "$ROOT"'
  script: echo ok
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	if result.Workflow.Name() != "test--value" {
		t.Fatalf("workflow name = %q", result.Workflow.Name())
	}
	job, ok := result.Workflow.Job("job")
	if !ok || job.Action.Env["JOB_REF"] != "value" {
		t.Fatalf("job = %#v", job)
	}
}

func TestPredefinedVariablesAreAvailableDuringJobExpansion(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `job:
  image: alpine:$CI_JOB_NAME
  variables:
    JOB_COPY: "$CI_JOB_NAME"
    STAGE_COPY: "$CI_JOB_STAGE"
    DIRECTORY: "$CI_PROJECT_DIR"
  rules:
    - if: '$CI_JOB_NAME == "job"'
  script: echo ok
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, _ := result.Workflow.Job("job")
	if job.Action.Image != "alpine:job" || job.Action.Env["JOB_COPY"] != "job" ||
		job.Action.Env["STAGE_COPY"] != "test" || job.Action.Env["DIRECTORY"] != workflow.WorkspacePlaceholder ||
		job.Action.Env["CI_PAGES_URL"] != "http://localhost:8080/" ||
		job.Action.Env["CI_PAGES_HOSTNAME"] != "localhost" {
		t.Fatalf("predefined variable expansion = %#v", job.Action)
	}
}

func TestPagesURLsAreLocalAndPathPrefixAware(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `pages:
  script: echo "$CI_PAGES_URL"
  pages: {path_prefix: mr-12}
ordinary:
  script: echo "$CI_PAGES_URL"
`)
	result := loadWithRequest(t, root, engine.LoadRequest{
		Predefined: map[string]string{
			"CI_PAGES_URL":      "https://localhost:8443/project/",
			"CI_PAGES_HOSTNAME": "localhost",
		},
	})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	pagesJob, ok := result.Workflow.Job("pages")
	if !ok || pagesJob.Action.Env["CI_PAGES_URL"] != "https://localhost:8443/project/mr-12/" ||
		pagesJob.Action.Env["CI_PAGES_HOSTNAME"] != "localhost" {
		t.Fatalf("Pages URL variables = %#v", pagesJob.Action.Env)
	}
	ordinary, ok := result.Workflow.Job("ordinary")
	if !ok || ordinary.Action.Env["CI_PAGES_URL"] != "https://localhost:8443/project/" {
		t.Fatalf("ordinary URL variables = %#v", ordinary.Action.Env)
	}
}

func TestDerivablePredefinedVariables(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `workflow:
  name: "Pipeline for $CI_COMMIT_REF_SLUG"
job:
  variables:
    COPY: "$CI_JOB_NAME_SLUG/$CI_JOB_GROUP_NAME/$CI_NODE_TOTAL/$CI_PIPELINE_NAME/$CI/$GITLAB_CI"
  rules:
    - if: '$CI == "true" && $CI_COMMIT_REF_SLUG == "feature-my-branch-v2"'
  script: echo ok
Build Job:
  parallel: 2
  script: echo ok
`)
	result := loadWithRequest(t, root, engine.LoadRequest{Context: engine.InvocationContext{Ref: "feature/My_Branch.v2"}})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if want := "job/job/1/Pipeline for feature-my-branch-v2/true/true"; !ok || job.Action.Env["COPY"] != want {
		t.Fatalf("COPY = %q, want %q", job.Action.Env["COPY"], want)
	}
	parallel, ok := result.Workflow.Job("Build Job 1/2")
	if !ok || parallel.Action.Env["CI_JOB_NAME_SLUG"] != "build-job-1-2" ||
		parallel.Action.Env["CI_JOB_GROUP_NAME"] != "Build Job" || parallel.Action.Env["CI_NODE_TOTAL"] != "2" {
		t.Fatalf("parallel job env = %#v", parallel.Action.Env)
	}

	write(t, root, ".gitlab-ci.yml", `variables:
  CI: "false"
job:
  variables:
    CI_COMMIT_REF_SLUG: custom
  rules:
    - if: '$CI == "false" && $CI_COMMIT_REF_SLUG == "custom"'
  script: echo ok
`)
	result = loadWithRequest(t, root, engine.LoadRequest{Context: engine.InvocationContext{Ref: "main"}})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, _ = result.Workflow.Job("job")
	if job.Action.Env["CI"] != "false" || job.Action.Env["CI_COMMIT_REF_SLUG"] != "custom" || job.Action.Env["GITLAB_CI"] != "true" {
		t.Fatalf("YAML must override derived predefined variables: %#v", job.Action.Env)
	}

	write(t, root, ".gitlab-ci.yml", `variables:
  CI_COMMIT_SHA: from-yaml
job:
  rules:
    - if: '$CI_COMMIT_BRANCH == "topic" && $CI_COMMIT_REF_SLUG == "topic" && $CI_PROJECT_PATH_SLUG == "my-group-sub-my-project" && $CI_PROJECT_NAMESPACE_SLUG == "my-group-sub"'
  script: echo ok
`)
	result = loadWithRequest(t, root, engine.LoadRequest{
		Variables: map[string]string{"CI_COMMIT_TITLE": "from-env"},
		Predefined: map[string]string{
			"CI_COMMIT_REF_NAME": "topic", "CI_COMMIT_BRANCH": "topic", "CI_COMMIT_SHA": "from-git", "CI_COMMIT_TITLE": "from-git",
			"CI_PROJECT_PATH": "My.Group/sub/my_project", "CI_PROJECT_NAMESPACE": "My.Group/sub",
		},
	})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, ok = result.Workflow.Job("job")
	if !ok || job.Action.Env["CI_COMMIT_SHA"] != "from-yaml" || job.Action.Env["CI_COMMIT_TITLE"] != "from-env" ||
		job.Action.Env["CI_COMMIT_BRANCH"] != "topic" || job.Action.Env["CI_COMMIT_REF_SLUG"] != "topic" {
		t.Fatalf("Git-derived defaults must have the lowest precedence: %#v", job.Action.Env)
	}

	write(t, root, ".gitlab-ci.yml", "job:\n  script: echo ok\n")
	result = load(t, root, ".gitlab-ci.yml")
	job, _ = result.Workflow.Job("job")
	for _, key := range []string{"CI_COMMIT_REF_SLUG", "CI_PIPELINE_NAME", "CI_PROJECT_PATH_SLUG", "CI_PROJECT_NAMESPACE_SLUG"} {
		if value, exists := job.Action.Env[key]; exists {
			t.Errorf("%s = %q without its source context", key, value)
		}
	}
}

func TestVariableExpansionPrecedenceAndRawValues(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `variables:
  ROOT: global
  RAW:
    value: "$ROOT"
    expand: false
  COMPOSED: "prefix-$RAW"
  CHOICE:
    value: one
    description: Choose a value
    options: [one, two]
workflow:
  rules:
    - when: always
      variables:
        ROOT: workflow
job:
  variables:
    ROOT: job
    COPY: "$COMPOSED"
    OVERRIDE: job
    RULE_ONLY: job
  image: "example:$COPY"
  script: echo ok
  rules:
    - when: on_success
      variables:
        OVERRIDE: rule
        RULE_ONLY: rule
isolated:
  inherit:
    variables: false
  variables:
    OVERRIDE: job
  script: echo ok
`)
	result := loadWithVariables(t, root, ".gitlab-ci.yml", map[string]string{"OVERRIDE": "pipeline"})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, _ := result.Workflow.Job("job")
	for key, expected := range map[string]string{
		"ROOT": "job", "RAW": "$ROOT", "COMPOSED": "prefix-$ROOT", "COPY": "prefix-$ROOT", "OVERRIDE": "pipeline", "RULE_ONLY": "rule",
	} {
		if got := job.Action.Env[key]; got != expected {
			t.Errorf("%s = %q, want %q", key, got, expected)
		}
	}
	if job.Action.Image != "example:prefix-$ROOT" {
		t.Errorf("image = %q", job.Action.Image)
	}
	isolated, _ := result.Workflow.Job("isolated")
	if isolated.Action.Env["OVERRIDE"] != "pipeline" {
		t.Errorf("pipeline variable was lost through inherit:variables: false")
	}
	if _, ok := isolated.Action.Env["ROOT"]; ok {
		t.Error("global variable should not be inherited")
	}
}

func TestInheritedAndOverriddenRawVariables(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `variables:
  ROOT: global
  RAW: {value: "$ROOT", expand: false}
  OTHER: ignored
selected:
  inherit:
    variables: [RAW, ROOT]
  script: echo ok
overridden:
  variables:
    RAW: {value: "$ROOT", expand: true}
    ROOT: job
  script: echo ok
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	selected, _ := result.Workflow.Job("selected")
	overridden, _ := result.Workflow.Job("overridden")
	if selected.Action.Env["RAW"] != "$ROOT" || selected.Action.Env["ROOT"] != "global" {
		t.Fatalf("selected environment = %#v", selected.Action.Env)
	}
	if _, ok := selected.Action.Env["OTHER"]; ok {
		t.Fatal("unexpected inherited variable")
	}
	if overridden.Action.Env["RAW"] != "job" {
		t.Fatalf("override environment = %#v", overridden.Action.Env)
	}
}

func TestVariableScalarForms(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `variables:
  INT: 42
  BOOL: true
  FLOAT: 1.25
  EMPTY: {description: No default value}
job:
  variables:
    JOB_INT: {value: 7, expand: false}
  rules:
    - variables:
        RULE_BOOL: false
  script: echo ok
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, _ := result.Workflow.Job("job")
	for key, expected := range map[string]string{
		"INT": "42", "BOOL": "true", "FLOAT": "1.25", "EMPTY": "", "JOB_INT": "7", "RULE_BOOL": "false",
	} {
		if got := job.Action.Env[key]; got != expected {
			t.Errorf("%s = %q, want %q", key, got, expected)
		}
	}
	if _, ok := job.Action.Env["EMPTY"]; !ok {
		t.Fatal("metadata-only variable should have an empty value")
	}
}

func TestConfigurationMetadataValidation(t *testing.T) {
	for name, test := range map[string]struct {
		content string
		code    string
	}{
		"invalid options":              {"variables:\n  X: {value: one, options: [two]}\njob:\n  script: echo x\n", "gitlab.variables.invalid"},
		"numeric options value":        {"variables:\n  X: {value: 1, options: ['1']}\njob:\n  script: echo x\n", "gitlab.variables.invalid"},
		"options without value":        {"variables:\n  X: {options: ['']}\njob:\n  script: echo x\n", "gitlab.variables.invalid"},
		"invalid expand":               {"variables:\n  X: {value: one, expand: perhaps}\njob:\n  script: echo x\n", "gitlab.variables.invalid"},
		"job variable description":     {"job:\n  variables:\n    X: {value: one, description: no}\n  script: echo x\n", "gitlab.variables.invalid"},
		"rule expand":                  {"job:\n  script: echo x\n  rules:\n    - variables:\n        X: {value: one, expand: false}\n", "gitlab.rules.invalid"},
		"unmatched rule expand":        {"job:\n  script: echo x\n  rules:\n    - when: always\n    - variables:\n        X: {value: one, expand: false}\n", "gitlab.rules.invalid"},
		"unmatched rule changes":       {"job:\n  script: echo x\n  rules:\n    - when: always\n    - changes: [[x]]\n", "gitlab.rules.invalid"},
		"cycle":                        {"variables:\n  X: '$Y'\n  Y: '$X'\njob:\n  script: echo x\n", "gitlab.variables.invalid"},
		"invalid workflow auto-cancel": {"workflow: {auto_cancel: {on_new_commit: unknown}}\njob:\n  script: echo x\n", "gitlab.workflow.invalid"},
		"bad workflow name":            {"workflow: {name: 42}\njob:\n  script: echo x\n", "gitlab.workflow.invalid"},
		"workflow name too long":       {"workflow:\n  name: '" + strings.Repeat("x", 256) + "'\njob:\n  script: echo x\n", "gitlab.workflow.invalid"},
		"bad description":              {"job:\n  description: [bad]\n  script: echo x\n", "gitlab.job.invalid"},
		"description too long":         {"job:\n  description: '" + strings.Repeat("é", 129) + "'\n  script: echo x\n", "gitlab.job.invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", test.content)
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != test.code {
				t.Fatalf("diagnostics = %#v, want %s", result.Diagnostics, test.code)
			}
		})
	}
}

func TestNestedStagesAndFieldBoundaries(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages: [build, [test, [deploy]]]
job:
  stage: deploy
  script: [echo first, [echo second, [echo third]]]
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, _ := result.Workflow.Job("job")
	if job.Group.Name != "deploy" || job.Group.Order != 3 ||
		!strings.Contains(strings.Join(job.Action.Args, " "), "echo first\necho second\necho third") {
		t.Fatalf("nested stages/scripts = %#v", job)
	}
	for name, content := range map[string]string{
		"stages duplicate": "stages: [build, [build]]\njob:\n  script: echo x\n",
		"stages too deep":  "stages: " + strings.Repeat("[", 11) + "test" + strings.Repeat("]", 11) + "\njob:\n  script: echo x\n",
		"extends nested":   "job:\n  extends: [[base]]\n  script: echo x\n",
		"exists nested":    "job:\n  script: echo x\n  rules:\n    - exists: [[file]]\n",
	} {
		t.Run(name, func(t *testing.T) {
			write(t, root, ".gitlab-ci.yml", content)
			if result := load(t, root, ".gitlab-ci.yml"); len(result.Diagnostics) == 0 {
				t.Fatal("expected a diagnostic")
			}
		})
	}
}
