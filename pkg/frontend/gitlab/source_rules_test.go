package gitlab_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	frontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/workflow"
)

func loadWithRequest(t *testing.T, root string, request engine.LoadRequest) engine.LoadResult {
	t.Helper()
	request.File = ".gitlab-ci.yml"
	request.Workspace = root
	result, err := (frontend.Frontend{}).Load(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestDuplicateKeysOptInAcrossSources(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `include:
  - local: included.yml
job:
  script: echo old
  script: echo new
`)
	write(t, root, "included.yml", `included:
  variables: {OLD: one}
  variables: {NEW: two}
  script: echo included
`)
	request := engine.LoadRequest{Workspace: root, File: ".gitlab-ci.yml", Merged: true}
	strict, err := (frontend.Frontend{}).Load(context.Background(), request)
	if err != nil || len(strict.Diagnostics) != 1 || !strings.Contains(strict.Diagnostics[0].Message, "duplicate YAML key") {
		t.Fatalf("strict diagnostics=%+v err=%v", strict.Diagnostics, err)
	}
	result, err := (frontend.Frontend{AllowDuplicateKeys: true}).Load(context.Background(), request)
	if err != nil || len(result.Diagnostics) != 0 || result.Merged == nil {
		t.Fatalf("permissive diagnostics=%+v err=%v", result.Diagnostics, err)
	}
	content := result.Merged.Content
	if !strings.Contains(content, "echo new") || strings.Contains(content, "echo old") ||
		!strings.Contains(content, "NEW: two") || strings.Contains(content, "OLD: one") {
		t.Fatalf("last value did not replace previous mapping:\n%s", content)
	}
}

func TestSpecInputsPreserveTypesAndValidateValues(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `spec:
  inputs:
    command:
      type: array
      default: [echo, default]
    target:
      type: string
      options: [test, production]
      regex: '^(test|production)$'
    release:
      default: $TAG
    retries:
      type: number
      options: [1, 2.0]
      default: 1
    prefix:
      default: deploy
    first:
      default: x
    second:
      default: y
---
"$[[ inputs.prefix ]]":
  script:
    - "$[[ inputs.command ]]"
    - echo "$[[ inputs.target | truncate(0, 4) ]]"
    - echo "$[[ inputs.command[1] ]]"
    - echo "$[[ inputs.release | expand_vars ]]"
job:
  image: "registry.example/$[[ inputs.target ]]"
  script:
    - "$[[ inputs.command ]]"
    - echo $[[ inputs.retries ]]
joined:
  script: "echo $[[ inputs.first ]]$[[ inputs.second ]]"
`)
	result := loadWithRequest(t, root, engine.LoadRequest{
		Inputs:    map[string]any{"command": []any{"echo", "typed"}, "target": "production", "retries": int64(2)},
		Variables: map[string]string{"TAG": "verified"},
	})
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok || job.Action.Image != "registry.example/production" ||
		!strings.Contains(strings.Join(job.Action.Args, " "), "echo\ntyped") ||
		!strings.Contains(strings.Join(job.Action.Args, " "), "echo 2") {
		t.Fatalf("typed inputs were not interpolated: %#v", job.Action)
	}
	joined, ok := result.Workflow.Job("joined")
	if !ok || !strings.Contains(strings.Join(joined.Action.Args, " "), "echo xy") {
		t.Fatalf("adjacent string inputs were not preserved: %#v", joined.Action)
	}
	deploy, ok := result.Workflow.Job("deploy")
	if !ok || !strings.Contains(strings.Join(deploy.Action.Args, " "), "echo\ntyped") ||
		!strings.Contains(strings.Join(deploy.Action.Args, " "), "prod") ||
		!strings.Contains(strings.Join(deploy.Action.Args, " "), `"verified"`) {
		t.Fatalf("array splice, key interpolation, or truncate failed: %#v", deploy.Action)
	}

	for name, inputs := range map[string]map[string]any{
		"missing required": {"command": []any{"echo"}},
		"bad option":       {"target": "staging"},
		"wrong type":       {"target": true},
		"unknown input":    {"not_declared": "value"},
	} {
		t.Run(name, func(t *testing.T) {
			invalid := loadWithRequest(t, root, engine.LoadRequest{Inputs: inputs})
			if len(invalid.Diagnostics) != 1 || invalid.Diagnostics[0].Code != "gitlab.config.invalid" {
				t.Fatalf("diagnostics = %#v", invalid.Diagnostics)
			}
		})
	}
}

func TestEmbeddedArrayInputsInJobVariables(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `spec:
  inputs:
    items:
      type: array
      default: [api, worker]
    settings:
      type: array
      default:
        - name: api
          enabled: true
          ports: [80, 443]
---
echo-inputs:
  variables:
    INPUT_ITEMS: {value: 'items: $[[ inputs.items ]]', expand: false}
    INPUT_SETTINGS: {value: 'settings: $[[ inputs.settings ]]', expand: false}
  script: printf '%s\n' "$INPUT_ITEMS" "$INPUT_SETTINGS"
`)
	result := loadWithRequest(t, root, engine.LoadRequest{})
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	job, ok := result.Workflow.Job("echo-inputs")
	if !ok {
		t.Fatal("echo-inputs job not found")
	}
	for name, want := range map[string]string{
		"INPUT_ITEMS":    `items: ["api", "worker"]`,
		"INPUT_SETTINGS": `settings: [{"name"=>"api", "enabled"=>true, "ports"=>[80, 443]}]`,
	} {
		if got := job.Action.Env[name]; got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestConditionalIncludesAndOccurrenceScopedInputs(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `include:
  - local: .ci/param.yml
    inputs: {which: first}
  - local: .ci/param.yml
    inputs: {which: second}
  - local: .ci/does-not-exist.yml
    rules:
      - if: '$ENABLE == "yes"'
job:
  script: echo root
`)
	write(t, root, ".ci/param.yml", `spec:
  inputs:
    which:
      type: string
---
include:
  - local: ".ci/$[[ inputs.which ]].yml"
`)
	write(t, root, ".ci/first.yml", "first:\n  script: echo first\n")
	write(t, root, ".ci/second.yml", "second:\n  script: echo second\n")
	result := loadWithRequest(t, root, engine.LoadRequest{Variables: map[string]string{"ENABLE": "no"}})
	if len(result.Diagnostics) != 0 || result.Workflow.Len() != 3 {
		t.Fatalf("load diagnostics=%#v jobs=%d", result.Diagnostics, result.Workflow.Len())
	}
	for _, name := range []string{"first", "second", "job"} {
		if _, ok := result.Workflow.Job(name); !ok {
			t.Errorf("job %q missing", name)
		}
	}
	if len(result.Sources) != 4 {
		t.Fatalf("source manifest = %#v, want the root, parameterized include, and two selected children", result.Sources)
	}
	for i := 1; i < len(result.Sources); i++ {
		if result.Sources[i-1].Identity >= result.Sources[i].Identity {
			t.Fatalf("source manifest is not sorted: %#v", result.Sources)
		}
	}
}

func TestConditionalIncludeRulesValidateAllEntriesBeforeMatching(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `include:
  - local: .ci/missing.yml
    rules:
      - when: always
      - unsupported: true
job:
  script: echo root
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.config.invalid" ||
		!strings.Contains(result.Diagnostics[0].Message, `include rule keyword "unsupported"`) {
		t.Fatalf("later include-rule validation diagnostics: %#v", result.Diagnostics)
	}
}

func TestReferencesFromNestedIncludesExecute(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `include:
  - local: includes/nested.yml
job:
  script:
    - !reference [.shared-scripts, setup]
    - echo "running the job"
  variables:
    MESSAGE: !reference [.shared-settings, variables, MESSAGE]
  after_script:
    - echo "$MESSAGE"
`)
	write(t, root, "includes/nested.yml", "include:\n  - local: includes/shared.yml\n")
	write(t, root, "includes/shared.yml", `.shared-scripts:
  setup:
    - echo "setup from a nested include"
.shared-settings:
  variables:
    MESSAGE: "cleanup from a nested include"
`)

	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok {
		t.Fatal("job missing")
	}
	if got := job.Action.Env["MESSAGE"]; got != "cleanup from a nested include" {
		t.Fatalf("referenced variable = %q", got)
	}
	if job.Action.Path == "" {
		t.Fatal("job shell missing")
	}
	if _, err := exec.LookPath(job.Action.Path); err != nil {
		t.Skipf("job shell is unavailable: %v", err)
	}
	command := exec.CommandContext(context.Background(), job.Action.Path, job.Action.Args...)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "MESSAGE=" + job.Action.Env["MESSAGE"]}
	output, err := command.CombinedOutput()
	var clean strings.Builder
	for _, line := range strings.SplitAfter(string(output), "\n") {
		if !strings.HasPrefix(line, "\x1eNODRA_TRACE\x1e") {
			clean.WriteString(line)
		}
	}
	output = []byte(clean.String())
	if err != nil {
		t.Fatalf("job failed: %v: %s", err, output)
	}
	want := "setup from a nested include\nrunning the job\ncleanup from a nested include\n"
	if string(output) != want {
		t.Fatalf("job output = %q, want %q", output, want)
	}
}

func TestHiddenReferenceDataAndNestedScripts(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `.snippets:
  extends: [not-a-parent]
  services: [unused]
  one:
    - echo ONE
  two:
    - !reference [.snippets, one]
    - echo TWO
  three:
    - !reference [.snippets, two]
    - echo THREE
.commands: [echo FOUR]
.command: echo FIVE
.selected-rules:
  - if: '$FLAG == "yes"'
  - when: never
job:
  script:
    - !reference [.snippets, three]
    - !reference [.commands]
    - !reference [.command]
  rules:
    - !reference [.selected-rules]
`)
	result := loadWithVariables(t, root, ".gitlab-ci.yml", map[string]string{"FLAG": "yes"})
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok {
		t.Fatal("job missing")
	}
	if len(job.Action.Args) == 0 {
		t.Fatal("job script missing")
	}
	want := "echo ONE\necho TWO\necho THREE\necho FOUR\necho FIVE"
	if got := job.Action.Args[len(job.Action.Args)-1]; !strings.HasSuffix(got, want) {
		t.Fatalf("referenced script = %q, want %q", got, want)
	}
}

func TestReusableRuleLists(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `.include_rules: &include_rules
  - if: '$FLAG == "yes"'
  - when: never
include:
  - local: shared.yml
    rules:
      - *include_rules
.local_rules: &local_rules
  - if: '$FLAG == "no"'
    when: never
  - !reference [.shared, rules]
workflow:
  rules:
    - *local_rules
    - when: never
job:
  script: echo ok
  rules:
    - *local_rules
    - when: never
reference_list:
  script: echo ok
  rules:
    - !reference [.shared, nested_rules]
    - when: never
alias_list:
  script: echo ok
  rules: *local_rules
excluded:
  script: echo no
  rules:
    - !reference [.shared, never]
    - when: always
`)
	write(t, root, "shared.yml", `.shared:
  rules:
    - if: '$FLAG == "yes"'
      variables: {SELECTED: referenced}
  nested_rules:
    - [{if: '$FLAG == "yes"'}]
  never: {when: never}
`)
	result := loadWithVariables(t, root, ".gitlab-ci.yml", map[string]string{"FLAG": "yes"})
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok {
		t.Fatal("job missing")
	}
	if got := job.Action.Env["SELECTED"]; got != "referenced" {
		t.Fatalf("selected rule variable = %q", got)
	}
	for _, name := range []string{"reference_list", "alias_list"} {
		if _, ok := result.Workflow.Job(name); !ok {
			t.Fatalf("%s job missing", name)
		}
	}
	if _, ok := result.Workflow.Job("excluded"); ok {
		t.Fatal("referenced never rule did not exclude job")
	}
}

func TestNestedRulesStillValidateAllEntries(t *testing.T) {
	for _, scope := range []string{"job", "workflow", "include"} {
		t.Run(scope, func(t *testing.T) {
			root := t.TempDir()
			prefix := ".rules: &rules\n  - when: always\n  - unsupported: true\n"
			var body string
			switch scope {
			case "job":
				body = "job:\n  script: echo ok\n  rules: [*rules]\n"
			case "workflow":
				body = "workflow:\n  rules: [*rules]\njob:\n  script: echo ok\n"
			case "include":
				body = "include:\n  - local: shared.yml\n    rules: [*rules]\njob:\n  script: echo ok\n"
			}
			write(t, root, ".gitlab-ci.yml", prefix+body)
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, `keyword "unsupported"`) {
				t.Fatalf("diagnostics: %#v", result.Diagnostics)
			}
		})
	}
}

func TestNestedRulesRejectNonMappings(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `.rules: &rules
  - when: always
  - not-a-rule
job:
  script: echo ok
  rules: [*rules]
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, "each rule must be a mapping") {
		t.Fatalf("diagnostics: %#v", result.Diagnostics)
	}
}

func TestHiddenTemplatesAreValidatedWhenExtended(t *testing.T) {
	for _, test := range []struct {
		name    string
		config  string
		code    string
		message string
	}{
		{
			name: "unknown inherited keyword",
			config: `.template:
  script: echo ok
  setup: echo ignored
job:
  extends: .template
`,
			code: "gitlab.keyword.unknown", message: `unknown keyword "setup"`,
		},
		{
			name: "unsupported inherited service option",
			config: `.base:
  services: [{name: redis, kubernetes: {namespace: test}}]
.template:
  extends: .base
job:
  extends: .template
  script: echo ok
`,
			code: "gitlab.job.invalid", message: `services:kubernetes`,
		},
		{
			name: "non-mapping parent",
			config: `.commands: [echo ok]
job:
  extends: .commands
  script: echo ok
`,
			code: "gitlab.extends.invalid", message: "must be a mapping",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", test.config)
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != test.code ||
				result.Diagnostics[0].JobID != "job" || !strings.Contains(result.Diagnostics[0].Message, test.message) {
				t.Fatalf("diagnostics = %#v, want %s containing %q for job", result.Diagnostics, test.code, test.message)
			}
		})
	}
}

func TestExtendsDepthThroughHiddenAndVisibleJobs(t *testing.T) {
	for _, test := range []struct {
		name       string
		parents    int
		viaVisible bool
		wantError  bool
	}{
		{name: "eleven links", parents: 11},
		{name: "eleven links through visible parent", parents: 10, viaVisible: true},
		{name: "twelve links", parents: 12, wantError: true},
		{name: "twelve links through visible parent", parents: 11, viaVisible: true, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			var config strings.Builder
			for i := 1; i <= test.parents; i++ {
				fmt.Fprintf(&config, ".parent_%d:\n", i)
				if i == test.parents {
					config.WriteString("  script: echo ok\n")
				} else {
					fmt.Fprintf(&config, "  extends: .parent_%d\n", i+1)
				}
			}
			if test.viaVisible {
				config.WriteString("parent:\n  extends: .parent_1\njob:\n  extends: parent\n")
			} else {
				config.WriteString("job:\n  extends: .parent_1\n")
			}
			write(t, root, ".gitlab-ci.yml", config.String())

			for i := 0; i < 20; i++ {
				result, err := (frontend.Frontend{MaxExtendsDepth: 11}).Load(context.Background(), engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root})
				if err != nil {
					t.Fatal(err)
				}
				if !test.wantError {
					if len(result.Diagnostics) != 0 {
						t.Fatalf("load diagnostics: %#v", result.Diagnostics)
					}
					continue
				}
				if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.extends.invalid" ||
					result.Diagnostics[0].JobID != "job" || !strings.Contains(result.Diagnostics[0].Message, "exceeds extends depth 11") {
					t.Fatalf("depth diagnostics: %#v", result.Diagnostics)
				}
			}
		})
	}
}

func TestExtendsDepthWithSharedHiddenParents(t *testing.T) {
	for _, test := range []struct {
		name      string
		chain     int
		deepFirst bool
		wantError bool
	}{
		{name: "eleven links shallow first", chain: 5},
		{name: "eleven links deep first", chain: 5, deepFirst: true},
		{name: "twelve links shallow first", chain: 6, wantError: true},
		{name: "twelve links deep first", chain: 6, deepFirst: true, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			var config strings.Builder
			config.WriteString(".base:\n  script: echo ok\n")
			parent := ".base"
			for i := 1; i <= 5; i++ {
				name := fmt.Sprintf(".branch_%d", i)
				fmt.Fprintf(&config, "%s:\n  extends: %s\n", name, parent)
				parent = name
			}
			for i := 1; i <= test.chain; i++ {
				name := fmt.Sprintf(".chain_%d", i)
				fmt.Fprintf(&config, "%s:\n  extends: %s\n", name, parent)
				parent = name
			}
			parents := []string{".branch_5", parent}
			if test.deepFirst {
				parents[0], parents[1] = parents[1], parents[0]
			}
			fmt.Fprintf(&config, "job:\n  extends: [%s]\n", strings.Join(parents, ", "))
			write(t, root, ".gitlab-ci.yml", config.String())

			result, err := (frontend.Frontend{MaxExtendsDepth: 11}).Load(context.Background(), engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root})
			if err != nil {
				t.Fatal(err)
			}
			if !test.wantError {
				if len(result.Diagnostics) != 0 {
					t.Fatalf("load diagnostics: %#v", result.Diagnostics)
				}
				return
			}
			if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.extends.invalid" ||
				result.Diagnostics[0].JobID != "job" || !strings.Contains(result.Diagnostics[0].Message, "exceeds extends depth 11") {
				t.Fatalf("depth diagnostics: %#v", result.Diagnostics)
			}
		})
	}
}

func TestSharedExtendsDAGHasBoundedResolutionWork(t *testing.T) {
	allocationsFor := func(levels int) float64 {
		root := t.TempDir()
		var config strings.Builder
		config.WriteString(".base:\n  script: echo ok\n")
		parents := []string{".base"}
		for level := 0; level < levels; level++ {
			var next []string
			for node := 0; node < 5; node++ {
				name := fmt.Sprintf(".level_%d_%d", level, node)
				fmt.Fprintf(&config, "%s:\n  extends: [%s]\n  variables: {LEVEL_%d: '%d'}\n",
					name, strings.Join(parents, ", "), level, node)
				next = append(next, name)
			}
			parents = next
		}
		fmt.Fprintf(&config, "first:\n  extends: .level_%d_0\nsecond:\n  extends: .level_%d_1\n", levels-1, levels-1)
		write(t, root, ".gitlab-ci.yml", config.String())

		return testing.AllocsPerRun(1, func() {
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 0 {
				t.Fatalf("load diagnostics: %#v", result.Diagnostics)
			}
			for name, want := range map[string]string{"first": "0", "second": "1"} {
				job, ok := result.Workflow.Job(name)
				if !ok || job.Action.Env["LEVEL_0"] != "4" || job.Action.Env[fmt.Sprintf("LEVEL_%d", levels-1)] != want {
					t.Fatalf("inherited variables for %s: %#v", name, job.Action.Env)
				}
			}
		})
	}
	small, large := allocationsFor(5), allocationsFor(6)
	if large > small*3 {
		t.Fatalf("shared extends graph allocations grew from %.0f to %.0f, want at most 3x", small, large)
	}
}

func TestExtendsCycleThroughHiddenTemplates(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `.first:
  extends: .second
.second:
  extends: .first
job:
  extends: .first
  script: echo ok
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.extends.invalid" ||
		!strings.Contains(result.Diagnostics[0].Message, "cycle") {
		t.Fatalf("cycle diagnostics: %#v", result.Diagnostics)
	}
}

func TestReferenceResolutionAcrossIncludesAndCycles(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `include: .ci/base.yml
job:
  extends: .base
  script:
    - echo before
    - !reference [.base, script]
`)
	write(t, root, ".ci/base.yml", `.commands:
  script: [echo nested, echo command]
.base:
  script:
    - !reference [.commands, script]
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics: %#v", result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok || !strings.Contains(strings.Join(job.Action.Args, " "), "echo before\necho nested\necho command") {
		t.Fatalf("referenced commands were not spliced: %#v", job.Action.Args)
	}

	write(t, root, ".gitlab-ci.yml", `.a:
  script: !reference [.b, script]
.b:
  script: !reference [.a, script]
job:
  script: echo ok
`)
	cycle := load(t, root, ".gitlab-ci.yml")
	if len(cycle.Diagnostics) != 1 || cycle.Diagnostics[0].Code != "gitlab.reference.invalid" ||
		!strings.Contains(cycle.Diagnostics[0].Message, "cycle") {
		t.Fatalf("reference cycle diagnostics: %#v", cycle.Diagnostics)
	}
}

func TestReferenceExpansionHasByteLimit(t *testing.T) {
	root := t.TempDir()
	var config strings.Builder
	config.WriteString(".base:\n  value: ")
	config.WriteString(strings.Repeat("x", 1<<20))
	config.WriteString("\njob:\n  script: echo ok\n  variables:\n")
	for index := 0; index < 9; index++ {
		fmt.Fprintf(&config, "    COPY_%d: !reference [.base, value]\n", index)
	}
	write(t, root, ".gitlab-ci.yml", config.String())

	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.reference.invalid" ||
		!strings.Contains(result.Diagnostics[0].Message, "expansion exceeds") {
		t.Fatalf("oversized reference expansion diagnostics: %#v", result.Diagnostics)
	}
}

func TestSpecHeaderGrammarRejectsUnrelatedDocuments(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `first:
  script: echo one
---
second:
  script: echo two
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.config.invalid" {
		t.Fatalf("unrelated multi-document config diagnostics: %#v", result.Diagnostics)
	}
}

func TestYAMLAliasExpansionIsBounded(t *testing.T) {
	root := t.TempDir()
	var config strings.Builder
	for level := 0; level < 7; level++ {
		fmt.Fprintf(&config, "values_%d: &values_%d [", level, level)
		for item := 0; item < 10; item++ {
			if item > 0 {
				config.WriteString(", ")
			}
			if level == 0 {
				config.WriteString("x")
			} else {
				fmt.Fprintf(&config, "*values_%d", level-1)
			}
		}
		config.WriteString("]\n")
	}
	config.WriteString("job:\n  script: echo safe\n")
	write(t, root, ".gitlab-ci.yml", config.String())

	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.config.invalid" ||
		!strings.Contains(result.Diagnostics[0].Message, "YAML alias expansion exceeds") {
		t.Fatalf("alias expansion diagnostics: %#v", result.Diagnostics)
	}
}

func TestYAMLAliasExpansionHasByteLimit(t *testing.T) {
	root := t.TempDir()
	var config strings.Builder
	config.WriteString("payload: &payload ")
	config.WriteString(strings.Repeat("x", 1<<20))
	config.WriteString("\nexpanded: [")
	for index := 0; index < 9; index++ {
		if index > 0 {
			config.WriteString(", ")
		}
		config.WriteString("*payload")
	}
	config.WriteString("]\njob:\n  script: echo safe\n")
	write(t, root, ".gitlab-ci.yml", config.String())

	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.config.invalid" ||
		!strings.Contains(result.Diagnostics[0].Message, "YAML alias expansion exceeds") ||
		!strings.Contains(result.Diagnostics[0].Message, "bytes") {
		t.Fatalf("alias byte expansion diagnostics: %#v", result.Diagnostics)
	}
}

func TestRulesChangesMatchesLiteralSpecialCharactersInPaths(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `job:
  rules:
    - changes: ["src/**"]
  script: echo selected
`)
	result := loadWithRequest(t, root, engine.LoadRequest{
		Context: engine.InvocationContext{ChangedPaths: []string{"src/feature@(x).go"}},
	})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	if _, ok := result.Workflow.Job("job"); !ok {
		t.Fatal("a legal path containing extglob characters was not matched")
	}

	if os.PathSeparator == '\\' {
		return
	}
	write(t, root, ".gitlab-ci.yml", `job:
  rules:
    - changes: ['src/a\\b.go']
  script: echo selected
`)
	result = loadWithRequest(t, root, engine.LoadRequest{
		Context: engine.InvocationContext{ChangedPaths: []string{`src/a\b.go`}},
	})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	if _, ok := result.Workflow.Job("job"); !ok {
		t.Fatal("backslash escape in a glob did not match a literal backslash in the path")
	}
}

func TestRulesNeedsReplacesJobNeeds(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages: [build, test]
first:
  stage: build
  script: echo first
second:
  stage: build
  script: echo second
consumer:
  stage: test
  needs: [first]
  rules:
    - if: '$PICK == "second"'
      needs: [second]
  script: echo consumer
`)
	result := loadWithRequest(t, root, engine.LoadRequest{Variables: map[string]string{"PICK": "second"}})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	consumer, ok := result.Workflow.Job("consumer")
	if !ok || len(consumer.Dependencies) != 1 || consumer.Dependencies[0].JobID != "second" {
		t.Fatalf("rules:needs did not replace job needs: %#v", consumer.Dependencies)
	}

	write(t, root, ".gitlab-ci.yml", `stages: [build, test]
first:
  stage: build
  script: echo first
consumer:
  stage: test
  needs: [first]
  rules:
    - needs: []
  script: echo consumer
`)
	result = load(t, root, ".gitlab-ci.yml")
	consumer, ok = result.Workflow.Job("consumer")
	if len(result.Diagnostics) != 0 || !ok || len(consumer.Dependencies) != 0 {
		t.Fatalf("empty rules:needs did not replace dependencies: diagnostics=%#v dependencies=%#v", result.Diagnostics, consumer.Dependencies)
	}
}

func TestRulesNeedsRetainsOptionalAndStageValidation(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages: [build, test]
omitted:
  stage: build
  rules:
    - when: never
  script: echo omitted
consumer:
  stage: test
  rules:
    - needs:
        - job: omitted
          optional: true
        - job: absent
          optional: true
  script: echo consumer
`)
	result := load(t, root, ".gitlab-ci.yml")
	consumer, ok := result.Workflow.Job("consumer")
	if len(result.Diagnostics) != 0 || !ok || len(consumer.Dependencies) != 0 {
		t.Fatalf("optional effective needs diagnostics=%#v dependencies=%#v", result.Diagnostics, consumer.Dependencies)
	}

	write(t, root, ".gitlab-ci.yml", `stages: [build, test]
later:
  stage: test
  script: echo later
consumer:
  stage: build
  rules:
    - needs: [later]
  script: echo consumer
`)
	result = load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.needs.stage" {
		t.Fatalf("effective needs stage diagnostics: %#v", result.Diagnostics)
	}
}

func TestRulesChangesRequireExplicitContextAndMatchGlobs(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `changed:
  rules:
    - changes: ["src/**/*.go", "docs/{guide,readme}.md"]
  script: echo changed
fallback:
  script: echo fallback
`)
	missing := load(t, root, ".gitlab-ci.yml")
	if len(missing.Diagnostics) != 1 || !strings.Contains(missing.Diagnostics[0].Message, "explicit changed-path context") {
		t.Fatalf("missing diff context diagnostics: %#v", missing.Diagnostics)
	}
	changed := loadWithRequest(t, root, engine.LoadRequest{
		Context: engine.InvocationContext{ChangedPaths: []string{"src/pkg/main.go"}},
	})
	if len(changed.Diagnostics) != 0 {
		t.Fatal(changed.Diagnostics)
	}
	if _, ok := changed.Workflow.Job("changed"); !ok {
		t.Fatal("changed job was not selected")
	}
	unchanged := loadWithRequest(t, root, engine.LoadRequest{Context: engine.InvocationContext{ChangedPaths: []string{}}})
	if len(unchanged.Diagnostics) != 0 {
		t.Fatal(unchanged.Diagnostics)
	}
	if _, ok := unchanged.Workflow.Job("changed"); ok {
		t.Fatal("changed job unexpectedly matched an empty diff")
	}
}

func TestRulesExistsObjectUsesRepositoryGlobAndRejectsEscapes(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, root, "docs/guide.md", "guide")
	write(t, root, ".gitlab-ci.yml", `directory:
  rules:
    - exists:
        paths: [docs/]
  script: echo directory
glob:
  rules:
    - exists:
        paths: ["docs/{guide,readme}.md"]
  script: echo glob
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 || result.Workflow.Len() != 2 {
		t.Fatalf("exists diagnostics=%#v jobs=%d", result.Diagnostics, result.Workflow.Len())
	}

	write(t, root, ".gitlab-ci.yml", `job:
  rules:
    - exists: ["../outside"]
  script: echo unsafe
`)
	result = load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.rules.invalid" {
		t.Fatalf("unsafe exists pattern diagnostics: %#v", result.Diagnostics)
	}

	write(t, root, ".gitlab-ci.yml", `job:
  rules:
    - exists: ["src/@(app|lib).go"]
  script: echo unsupported
`)
	result = load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, "extglob") {
		t.Fatalf("unsupported extglob diagnostics: %#v", result.Diagnostics)
	}
}

func TestInvocationRefAndEventDriveGitLabRuleVariables(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `job:
  rules:
    - if: '$CI_PIPELINE_SOURCE == "push" && $CI_COMMIT_REF_NAME == "main"'
  script: echo contextual
fallback:
  script: echo fallback
`)
	result := loadWithRequest(t, root, engine.LoadRequest{
		Context: engine.InvocationContext{Ref: "main", Event: "push"},
	})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	if _, ok := result.Workflow.Job("job"); !ok {
		t.Fatal("explicit ref/event context was not used for rules:if")
	}
	missing := load(t, root, ".gitlab-ci.yml")
	if len(missing.Diagnostics) != 0 {
		t.Fatalf("missing ref/event context diagnostics: %#v", missing.Diagnostics)
	}
	if _, ok := missing.Workflow.Job("job"); ok {
		t.Fatal("job with undefined ref/event context should not match")
	}
}

func TestRunIDBecomesPipelineID(t *testing.T) {
	const runID = "0123456789abcdef0123456789abcdef"
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `job:
  rules:
    - if: '$CI_PIPELINE_ID == "`+runID+`"'
  cache:
    key: cache-$CI_PIPELINE_ID
    paths: [out]
  script: echo $CI_PIPELINE_ID
bridge:
  trigger:
    include: child.yml
    forward:
      pipeline_variables: true
`)
	write(t, root, "child.yml", "child:\n  script: echo child\n")
	result := loadWithRequest(t, root, engine.LoadRequest{RunID: runID})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok || job.Action.Env["CI_PIPELINE_ID"] != runID || len(job.Caches) != 1 || job.Caches[0].Key != "cache-"+runID {
		t.Fatalf("pipeline ID not exposed at load time: %#v", job)
	}
	bridge, _ := result.Workflow.Job("bridge")
	child, ok := bridge.Trigger.Workflow.Job("child")
	if !ok || bridge.Trigger.RunID == runID || !workflow.ValidRunID(bridge.Trigger.RunID) ||
		child.Action.Env["CI_PIPELINE_ID"] != bridge.Trigger.RunID {
		t.Fatalf("child pipeline ID = %q, trigger run ID = %q", child.Action.Env["CI_PIPELINE_ID"], bridge.Trigger.RunID)
	}

	overridden := loadWithRequest(t, root, engine.LoadRequest{RunID: runID, Variables: map[string]string{"CI_PIPELINE_ID": runID}})
	if job, ok := overridden.Workflow.Job("job"); !ok || job.Action.Env["CI_PIPELINE_ID"] != runID {
		t.Fatalf("supplied CI_PIPELINE_ID was not preserved: %#v %#v", job, overridden.Diagnostics)
	}
	supplied := loadWithRequest(t, root, engine.LoadRequest{RunID: runID, Variables: map[string]string{"CI_PIPELINE_ID": "42"}})
	if _, ok := supplied.Workflow.Job("job"); ok {
		t.Fatal("--env CI_PIPELINE_ID did not take precedence over the run ID")
	}
	bridge, _ = supplied.Workflow.Job("bridge")
	if child, _ := bridge.Trigger.Workflow.Job("child"); child.Action.Env["CI_PIPELINE_ID"] != "42" || !workflow.ValidRunID(bridge.Trigger.RunID) {
		t.Fatalf("forwarded CI_PIPELINE_ID = %q, trigger run ID = %q", child.Action.Env["CI_PIPELINE_ID"], bridge.Trigger.RunID)
	}
	invalid := loadWithRequest(t, root, engine.LoadRequest{RunID: "not-hex"})
	if len(invalid.Diagnostics) != 1 || invalid.Diagnostics[0].Code != "gitlab.context.invalid" {
		t.Fatalf("invalid run ID diagnostics: %#v", invalid.Diagnostics)
	}
}

func TestDiagnosticsRetainIncludedSourceMarks(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "include: .ci/job.yml\n")
	write(t, root, ".ci/job.yml", "bad:\n  tags: true\n  script: echo invalid\n")
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 {
		t.Fatalf("diagnostics: %#v", result.Diagnostics)
	}
	diagnostic := result.Diagnostics[0]
	expected, err := os.Stat(filepath.Join(root, ".ci/job.yml"))
	if err != nil {
		t.Fatal(err)
	}
	actual, err := os.Stat(diagnostic.Source)
	if err != nil {
		t.Fatal(err)
	}
	if diagnostic.JobID != "bad" || !os.SameFile(expected, actual) ||
		diagnostic.Line != 2 || diagnostic.Column != 3 {
		t.Fatalf("diagnostic source mark = %#v", diagnostic)
	}
}

func TestJobKeywordDiagnosticProvenance(t *testing.T) {
	tests := []struct {
		name, included, root, source string
		line, column                 int
	}{
		{
			name:     "merged job retains included field",
			included: "job:\n  tags: true\n  script: echo ok\n",
			root:     "include: child.yml\njob:\n  retry: 1\n",
			source:   "child.yml", line: 2, column: 3,
		},
		{
			name:     "inherited unknown keyword",
			included: ".base:\n  misspelled: true\n  script: echo ok\n",
			root:     "include: child.yml\njob:\n  extends: .base\n",
			source:   "child.yml", line: 2, column: 3,
		},
		{
			name:     "inherited script",
			included: ".base:\n  script: 42\n",
			root:     "include: child.yml\njob:\n  extends: .base\n",
			source:   "child.yml", line: 2, column: 3,
		},
		{
			name:     "override wins",
			included: ".base:\n  tags: [valid]\n  script: echo ok\n",
			root:     "include: child.yml\njob:\n  extends: .base\n  tags: true\n",
			source:   ".gitlab-ci.yml", line: 4, column: 3,
		},
		{
			name:     "inherited rules",
			included: ".base:\n  rules: invalid\n  script: echo ok\n",
			root:     "include: child.yml\njob:\n  extends: .base\n",
			source:   "child.yml", line: 2, column: 3,
		},
		{
			name:     "inherited job input expression",
			included: ".base:\n  script: 'echo ${{ job.inputs.missing }}'\n",
			root:     "include: child.yml\njob:\n  extends: .base\n",
			source:   "child.yml", line: 2, column: 3,
		},
		{
			name:     "later parent overrides earlier parent",
			included: ".first:\n  script: echo ok\n.second:\n  script: 42\n",
			root:     "include: child.yml\njob:\n  extends: [.first, .second]\n",
			source:   "child.yml", line: 4, column: 3,
		},
		{
			name:     "yaml merge inherits keyword",
			included: ".base: &base\n  script: 42\njob:\n  <<: *base\n",
			root:     "include: child.yml\n",
			source:   "child.yml", line: 2, column: 3,
		},
		{
			name:     "default keyword",
			included: "default:\n  tags: true\n",
			root:     "include: child.yml\njob:\n  script: echo ok\n",
			source:   "child.yml", line: 2, column: 3,
		},
		{
			name:     "expanded matrix job",
			included: ".base:\n  tags: true\n  script: echo ok\n",
			root:     "include: child.yml\njob:\n  extends: .base\n  parallel:\n    matrix: [{OS: [linux]}]\n",
			source:   "child.yml", line: 2, column: 3,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", test.root)
			write(t, root, "child.yml", test.included)
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 1 {
				t.Fatalf("diagnostics: %#v", result.Diagnostics)
			}
			d := result.Diagnostics[0]
			if d.Source != canonicalPath(t, filepath.Join(root, test.source)) || d.Line != test.line || d.Column != test.column {
				t.Fatalf("diagnostic = %#v, want %s:%d:%d", d, test.source, test.line, test.column)
			}
		})
	}
}

func TestDiagnosticsDoNotInventLineNumbers(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "stages: [build]\n")
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Line != 0 || result.Diagnostics[0].Column != 0 {
		t.Fatalf("diagnostics: %#v", result.Diagnostics)
	}
}

func TestMergedMappingDiagnosticDoesNotGuessSource(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "include: child.yml\njob:\n  variables:\n    GOOD: ok\n")
	write(t, root, "child.yml", "job:\n  variables:\n    BAD: []\n  script: echo ok\n")
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 {
		t.Fatalf("diagnostics: %#v", result.Diagnostics)
	}
	d := result.Diagnostics[0]
	if !strings.Contains(d.Message, `variable "BAD"`) || d.Source != "" || d.Line != 0 || d.Column != 0 {
		t.Fatalf("ambiguous diagnostic = %#v", d)
	}
}

func TestInheritedExtendsErrorLocation(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "include: child.yml\njob:\n  extends: .base\n")
	write(t, root, "child.yml", ".base:\n  extends: .missing\n")
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 {
		t.Fatalf("diagnostics: %#v", result.Diagnostics)
	}
	d := result.Diagnostics[0]
	if d.Source != canonicalPath(t, filepath.Join(root, "child.yml")) || d.Line != 2 || d.Column != 3 {
		t.Fatalf("extends diagnostic = %#v", d)
	}
}

func TestUnknownTopLevelKeywordLocation(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "include: child.yml\njob:\n  script: echo ok\n")
	write(t, root, "child.yml", "\nunknown_keyword: true\n")
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 {
		t.Fatalf("diagnostics: %#v", result.Diagnostics)
	}
	d := result.Diagnostics[0]
	if d.Code != "gitlab.keyword.unknown" || d.Source != canonicalPath(t, filepath.Join(root, "child.yml")) || d.Line != 2 || d.Column != 1 {
		t.Fatalf("top-level diagnostic = %#v", d)
	}
}

func TestYAMLSourceErrorLocations(t *testing.T) {
	tests := []struct {
		name, content, message string
		line, column           int
	}{
		{"duplicate key", "job:\n  script: echo first\n  script: echo second\n", "duplicate YAML key", 3, 3},
		{"unsupported tag", "job:\n  script: !unknown echo\n", "YAML tag", 2, 11},
		{"non-string key", "job:\n  42: value\n", "mapping keys", 2, 3},
		{"invalid merge", "job:\n  <<: 42\n", "YAML merge value", 2, 3},
		{"invalid syntax", "job:\n  script: [one, two\n", "yaml:", 1, 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", "include: .ci/job.yml\n")
			write(t, root, ".ci/job.yml", test.content)
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 1 {
				t.Fatalf("diagnostics: %#v", result.Diagnostics)
			}
			d := result.Diagnostics[0]
			if d.Source != canonicalPath(t, filepath.Join(root, ".ci/job.yml")) || d.Line != test.line ||
				d.Column != test.column || !strings.Contains(d.Message, test.message) {
				t.Fatalf("diagnostic = %#v, want %s at %d:%d", d, test.message, test.line, test.column)
			}
		})
	}
}

func TestReferenceErrorLocation(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "include: child.yml\n")
	write(t, root, "child.yml", "job:\n  script: !reference [.missing, script]\n")
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 1 {
		t.Fatalf("diagnostics: %#v", result.Diagnostics)
	}
	d := result.Diagnostics[0]
	if d.Code != "gitlab.reference.invalid" || d.Source != canonicalPath(t, filepath.Join(root, "child.yml")) || d.Line != 2 || d.Column != 11 {
		t.Fatalf("reference diagnostic = %#v", d)
	}
}

func TestRulesChangesCompareToUsesDistinctDiffContext(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `job:
  rules:
    - changes:
        paths: [src/**]
        compare_to: main
  script: echo matched
fallback:
  script: echo fallback
`)
	missing := loadWithRequest(t, root, engine.LoadRequest{Context: engine.InvocationContext{ChangesByRef: map[string][]string{}}})
	if len(missing.Diagnostics) != 1 || !strings.Contains(missing.Diagnostics[0].Message, `compare_to "main"`) {
		t.Fatalf("missing compare_to context diagnostics: %#v", missing.Diagnostics)
	}
	matched := loadWithRequest(t, root, engine.LoadRequest{
		Context: engine.InvocationContext{ChangesByRef: map[string][]string{"main": {"src/a.go"}}},
	})
	if len(matched.Diagnostics) != 0 {
		t.Fatal(matched.Diagnostics)
	}
	if _, ok := matched.Workflow.Job("job"); !ok {
		t.Fatal("compare_to diff did not match")
	}
}

func TestSourceResolutionRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.yml")
	if err := os.WriteFile(outside, []byte("job:\n  script: echo outside\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linked.yml")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	for _, local := range []string{"linked.yml", "/linked.yml"} {
		t.Run(local, func(t *testing.T) {
			write(t, root, ".gitlab-ci.yml", "include: "+local+"\n")
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, "escapes the workspace") {
				t.Fatalf("symlink escape diagnostics: %#v", result.Diagnostics)
			}
		})
	}
}

func BenchmarkLoadLargeIncludeGraphRulesAndReferences(b *testing.B) {
	root := b.TempDir()
	for i := 0; i < 16; i++ {
		writeBenchmarkFile(b, root, filepath.Join(".ci", "include-"+strconv.Itoa(i)+".yml"),
			".commands:\n  script: [echo base, echo shared]\njob"+strconv.Itoa(i)+":\n  script: !reference [.commands, script]\n")
	}
	var config strings.Builder
	config.WriteString("include:\n")
	for i := 0; i < 16; i++ {
		config.WriteString("  - local: .ci/include-")
		config.WriteString(strconv.Itoa(i))
		config.WriteString(".yml\n")
	}
	config.WriteString("selected:\n  rules:\n")
	for i := 0; i < 40; i++ {
		config.WriteString("    - exists: [.missing-")
		config.WriteString(strconv.Itoa(i))
		config.WriteString("]\n")
	}
	config.WriteString("    - when: always\n  script: echo selected\n")
	writeBenchmarkFile(b, root, ".gitlab-ci.yml", config.String())
	frontend := frontend.Frontend{}
	request := engine.LoadRequest{
		File: ".gitlab-ci.yml", Workspace: root, Variables: map[string]string{"SELECT": "no"},
	}
	b.ReportAllocs()

	for b.Loop() {
		result, err := frontend.Load(context.Background(), request)
		if err != nil || len(result.Diagnostics) != 0 {
			b.Fatalf("load failed: err=%v diagnostics=%#v", err, result.Diagnostics)
		}
	}
}

func writeBenchmarkFile(b *testing.B, root, name, contents string) {
	b.Helper()
	file := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
		b.Fatal(err)
	}
}
