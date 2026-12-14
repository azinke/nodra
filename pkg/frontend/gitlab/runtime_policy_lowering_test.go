package gitlab_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/backend/local"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestLocalRetryUsesMainScriptExitStatus(t *testing.T) {
	for _, test := range []struct {
		name     string
		script   int
		after    int
		retry    string
		attempts int
	}{
		{"success despite cleanup failure", 0, 23, "2", 1},
		{"default retries script failure", 17, 0, "2", 3},
		{"runner selector excludes build failure", 17, 0, "{max: 2, when: runner_system_failure}", 1},
		{"exit selector uses main status", 17, 23, "{max: 2, exit_codes: [17]}", 3},
		{"exit selector ignores cleanup status", 17, 23, "{max: 2, exit_codes: [23]}", 1},
		{"explicit 124 is not a timeout", 124, 0, "{max: 2, when: job_execution_timeout}", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", fmt.Sprintf(`job:
  script: exit %d
  after_script: exit %d
  retry: %s
`, test.script, test.after, test.retry))
			loaded := load(t, root, ".gitlab-ci.yml")
			if len(loaded.Diagnostics) != 0 {
				t.Fatal(loaded.Diagnostics)
			}
			backend, err := local.New(local.Options{Workspace: root})
			if err != nil {
				t.Fatal(err)
			}
			runner, err := engine.New(engine.Options{Backends: map[string]engine.Backend{"local": backend}})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			planned, err := runner.Plan(ctx, engine.PlanRequest{Workflow: loaded.Workflow, Backend: "local"})
			if err != nil || planned.Plan == nil {
				t.Fatalf("plan=%#v, error=%v", planned, err)
			}
			result, err := runner.Run(ctx, planned.Plan, engine.RunOptions{})
			if err != nil || len(result.Jobs) != 1 {
				t.Fatalf("run=%#v, error=%v", result, err)
			}
			status, outcome := engine.StatusSuccess, engine.OutcomeSuccess
			var failure workflow.FailureKind
			if test.script != 0 {
				status, outcome, failure = engine.StatusFailed, engine.OutcomeFailed, workflow.FailureScript
			}
			job := result.Jobs[0]
			if result.Outcome != outcome || job.Status != status || len(job.Attempts) != test.attempts {
				t.Fatalf("run=%#v; want outcome=%s status=%s attempts=%d", result, outcome, status, test.attempts)
			}
			for _, attempt := range job.Attempts {
				if attempt.ExitCode != test.script || attempt.FailureKind != failure {
					t.Fatalf("attempt=%#v; want exit=%d failure=%s", attempt, test.script, failure)
				}
			}
		})
	}
}

func TestDefaultInheritanceForAllSupportedKeywords(t *testing.T) {
	root := t.TempDir()
	config := `variables:
  GLOBAL: global
default:
  image: alpine:3.20
  before_script: [echo default-before]
  after_script: [echo default-after]
  retry: 1
  timeout: 1 minute
  interruptible: true
  variables:
    DEFAULT_VAR: default
.common:
  script: echo main
all:
  extends: .common
explicit_all:
  extends: .common
  inherit:
    default: true
none:
  extends: .common
  inherit:
    default: false
empty:
  extends: .common
  inherit:
    default: []
multiple:
  extends: .common
  inherit:
    default: [image, timeout, variables]
own:
  extends: .common
  image: own:image
  before_script: [echo own-before]
  after_script: [echo own-after]
  retry: 2
  timeout: 2 minutes
  interruptible: true
  variables:
    OWN_VAR: own
`
	keywords := []string{"image", "before_script", "after_script", "retry", "timeout", "interruptible", "variables"}
	for _, key := range keywords {
		config += fmt.Sprintf("only_%s:\n  extends: .common\n  inherit:\n    default: [%s]\n", key, key)
		config += fmt.Sprintf("scalar_%s:\n  extends: .common\n  inherit:\n    default: %s\n", key, key)
	}
	write(t, root, ".gitlab-ci.yml", config)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	if got, want := result.Workflow.Len(), 6+2*len(keywords); got != want {
		t.Fatalf("job count = %d, want %d", got, want)
	}

	for _, job := range result.Workflow.Jobs() {
		args := strings.Join(job.Action.Args, " ")
		actual := map[string]bool{
			"image":         job.Action.Image == "alpine:3.20",
			"before_script": strings.Contains(args, "echo default-before"),
			"after_script":  strings.Contains(args, "echo default-after"),
			"retry":         job.Retries == 1,
			"timeout":       job.Action.Timeout == time.Minute,
			"interruptible": job.Interruptible && job.ID != "own",
			"variables":     job.Action.Env["DEFAULT_VAR"] == "default",
		}
		for _, key := range keywords {
			want := job.ID == "all" || job.ID == "explicit_all" || job.ID == "only_"+key ||
				job.ID == "scalar_"+key || job.ID == "multiple" && (key == "image" || key == "timeout" || key == "variables")
			if actual[key] != want {
				t.Errorf("%s: inherited %s = %t, want %t", job.ID, key, actual[key], want)
			}
		}
		if job.Action.Env["GLOBAL"] != "global" {
			t.Errorf("%s: inherit:default should not affect global variables", job.ID)
		}
	}
	own, ok := result.Workflow.Job("own")
	if !ok || own.Action.Image != "own:image" || own.Retries != 2 || own.Action.Timeout != 2*time.Minute ||
		!own.Interruptible || own.Action.Env["OWN_VAR"] != "own" ||
		!strings.Contains(strings.Join(own.Action.Args, " "), "echo own-before") ||
		!strings.Contains(strings.Join(own.Action.Args, " "), "echo own-after") {
		t.Fatalf("explicit job keywords were not preserved: %#v", own)
	}
}

func TestVariableInheritanceScalarSelector(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `variables:
  KEEP: kept
  DROP: dropped
job:
  inherit:
    variables: KEEP
  script: echo main
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok || job.Action.Env["KEEP"] != "kept" {
		t.Fatalf("selected variable missing: %#v", job.Action.Env)
	}
	if _, ok := job.Action.Env["DROP"]; ok {
		t.Fatal("unselected variable inherited")
	}
}

func TestDefaultAndGlobalVariableInheritanceAreIndependent(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `variables:
  KEEP: global
  DROP: global
default:
  variables:
    FROM_DEFAULT: default
.base:
  script: echo main
all:
  extends: .base
no_defaults:
  extends: .base
  inherit:
    default: false
no_globals:
  extends: .base
  inherit:
    variables: false
selected:
  extends: .base
  inherit:
    variables: [KEEP]
empty:
  extends: .base
  inherit:
    variables: []
none:
  extends: .base
  inherit: false
own:
  extends: .base
  inherit: false
  variables:
    OWN: job
`)
	result := loadWithVariables(t, root, ".gitlab-ci.yml", map[string]string{"SUPPLIED": "pipeline"})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	for _, test := range []struct {
		name                 string
		keep, drop, def, own bool
	}{
		{"all", true, true, true, false},
		{"no_defaults", true, true, false, false},
		{"no_globals", false, false, true, false},
		{"selected", true, false, true, false},
		{"empty", false, false, true, false},
		{"none", false, false, false, false},
		{"own", false, false, false, true},
	} {
		job, ok := result.Workflow.Job(test.name)
		if !ok {
			t.Errorf("%s: job missing", test.name)
			continue
		}
		for key, want := range map[string]bool{
			"KEEP": test.keep, "DROP": test.drop, "FROM_DEFAULT": test.def, "OWN": test.own, "SUPPLIED": true,
		} {
			if _, got := job.Action.Env[key]; got != want {
				t.Errorf("%s: variable %s present = %t, want %t", test.name, key, got, want)
			}
		}
	}
}

func TestRuntimePoliciesLowerWithInheritanceAndRuleOverrides(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `variables:
  RESOURCE: shared
workflow:
  auto_cancel:
    on_new_commit: interruptible
    on_job_failure: all
  rules:
    - when: always
      auto_cancel:
        on_new_commit: none
default:
  interruptible: true
  retry:
    max: 1
    when: [script_failure]
build:
  stage: build
  script: exit 17
  allow_failure:
    exit_codes: [17, 18]
  retry:
    max: 2
    when: [script_failure]
    exit_codes: [17]
  when: delayed
  start_in: 30 seconds
  resource_group: $RESOURCE
  interruptible: false
manual:
  script: echo manual
  when: manual
  manual_confirmation: Confirm deployment
rule_delayed:
  script: echo delayed
  rules:
    - when: delayed
      start_in: 2 minutes
      interruptible: false
matrix:
  script: echo matrix
  parallel:
    matrix:
      - OS: [linux, mac]
  resource_group: lock-$CI_MATRIX_OS
  allow_failure:
    exit_codes: 7
no_defaults:
  inherit:
    default: false
  script: echo plain
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}

	build, ok := result.Workflow.Job("build")
	if !ok {
		t.Fatal("build job was not lowered")
	}
	if build.Delay != 30*time.Second || build.AllowFailure || !reflect.DeepEqual(build.AllowFailureExitCodes, []int{17, 18}) ||
		build.Retries != 2 || build.RetryPolicy == nil ||
		!reflect.DeepEqual(build.RetryPolicy.When, []workflow.FailureKind{workflow.FailureScript}) ||
		!reflect.DeepEqual(build.RetryPolicy.ExitCodes, []int{17}) ||
		build.ResourceGroup != "shared" || build.Interruptible {
		t.Fatalf("build policy = %#v", build)
	}

	manual, ok := result.Workflow.Job("manual")
	if !ok || !manual.Manual || manual.ManualConfirmation != "Confirm deployment" || !manual.Interruptible ||
		manual.Retries != 1 || manual.RetryPolicy == nil {
		t.Fatalf("manual job = %#v, found %t", manual, ok)
	}
	delayed, ok := result.Workflow.Job("rule_delayed")
	if !ok || delayed.Delay != 2*time.Minute || delayed.Interruptible {
		t.Fatalf("rule-delayed job = %#v, found %t", delayed, ok)
	}
	for _, id := range []string{"matrix: [linux]", "matrix: [mac]"} {
		job, ok := result.Workflow.Job(id)
		if !ok || job.ResourceGroup == "" || !reflect.DeepEqual(job.AllowFailureExitCodes, []int{7}) {
			t.Errorf("%s policy = %#v, found %t", id, job, ok)
		}
	}
	noDefaults, ok := result.Workflow.Job("no_defaults")
	if !ok || noDefaults.Interruptible || noDefaults.Retries != 0 || noDefaults.RetryPolicy != nil {
		t.Fatalf("job with inherit:default:false = %#v, found %t", noDefaults, ok)
	}

	policies := result.Workflow.Policies()
	if policies.AutoCancel.OnNewCommit != workflow.AutoCancelNone ||
		policies.AutoCancel.OnJobFailure != workflow.AutoCancelOnJobFailureAll {
		t.Fatalf("workflow policies = %#v", policies)
	}
}

func TestRuntimePolicyLoweringRejectsUnsupportedAndInvalidForms(t *testing.T) {
	tests := map[string]string{
		"rule allow failure mapping": `job:
  script: echo x
  rules:
    - allow_failure: {exit_codes: [1]}
`,
		"retry max out of range": `job:
  script: echo x
  retry: {max: 3, when: [script_failure]}
`,
		"invalid retry reason": `job:
  script: echo x
  retry: {max: 1, when: [123]}
`,
		"empty retry reasons": `job:
  script: echo x
  retry: {max: 0, when: []}
`,
		"empty retry reason": `job:
  script: echo x
  retry: {max: 1, when: ""}
`,
		"blank retry reason among valid and unsupported reasons": `job:
  script: echo x
  retry: {max: 0, when: [script_failure, scheduler_failure, "  "]}
`,
		"fractional retry exit code": `job:
  script: echo x
  retry: {max: 1, exit_codes: [1.5]}
`,
		"delayed without start in": `job:
  script: echo x
  when: delayed
`,
		"start in without delayed": `job:
  script: echo x
  when: always
  start_in: 1 second
`,
		"top-level start in with rules": `job:
  script: echo x
  start_in: 1 second
  rules:
    - when: always
`,
		"rule start in without delayed": `job:
  script: echo x
  rules:
    - when: always
      start_in: 1 second
`,
		"manual confirmation on automatic job": `job:
  script: echo x
  manual_confirmation: Confirm
`,
		"empty resource group": `job:
  script: echo x
  resource_group: ""
`,
		"invalid workflow rule auto cancel": `workflow:
  rules:
    - when: always
      auto_cancel: {on_job_failure: unknown}
job:
  script: echo x
`,
	}

	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", content)
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 1 || result.Diagnostics[0].Severity != workflow.SeverityError {
				t.Fatalf("result = %#v, want one configuration error", result)
			}
		})
	}
}

func TestRunnerSystemFailureRetryPolicy(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `system:
  script: echo x
  retry: {max: 2, when: runner_system_failure}
combined:
  script: echo x
  retry: {max: 1, when: [script_failure, runner_system_failure, stuck_or_timeout_failure, runner_system_failure, job_execution_timeout], exit_codes: [17]}
stuck:
  script: echo x
  retry: {max: 1, when: stuck_or_timeout_failure}
disabled:
  script: echo x
  retry: {max: 0, when: [runner_system_failure]}
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	tests := []struct {
		id      string
		retries int
		policy  *workflow.RetryPolicy
	}{
		{"system", 2, &workflow.RetryPolicy{When: []workflow.FailureKind{workflow.FailureRunnerSystem}}},
		{"combined", 1, &workflow.RetryPolicy{
			When: []workflow.FailureKind{workflow.FailureScript, workflow.FailureRunnerSystem, workflow.FailureJobTimeout}, ExitCodes: []int{17},
		}},
		{"stuck", 1, &workflow.RetryPolicy{When: []workflow.FailureKind{workflow.FailureJobTimeout}}},
		{"disabled", 0, nil},
	}
	for _, test := range tests {
		job, ok := result.Workflow.Job(test.id)
		if !ok || job.Retries != test.retries || !reflect.DeepEqual(job.RetryPolicy, test.policy) {
			t.Errorf("%s retries = %d, policy = %#v, found %t", test.id, job.Retries, job.RetryPolicy, ok)
		}
	}
}

func TestIgnoredRetryReasons(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `interrupted:
  script: exit 1
  retry: {max: 2, when: runner_interrupted}
api:
  script: exit 1
  retry: {max: 2, when: api_failure}
hosted:
  script: exit 1
  retry: {max: 1, when: [api_failure, runner_interrupted]}
unknown:
  script: exit 1
  retry: {max: 1, when: [scheduler_failure, future_failure, scheduler_failure]}
combined:
  script: exit 1
  retry: {max: 1, when: [scheduler_failure, script_failure, runner_system_failure]}
exit_codes:
  script: exit 17
  retry: {max: 1, when: scheduler_failure, exit_codes: [17]}
disabled:
  script: exit 1
  retry: {max: 0, when: scheduler_failure}
`)
	result := load(t, root, ".gitlab-ci.yml")
	wantWarnings := map[string][]string{
		"interrupted": {"runner_interrupted"},
		"api":         {"api_failure"},
		"hosted":      {"api_failure", "runner_interrupted"},
		"unknown":     {"scheduler_failure", "future_failure"},
		"combined":    {"scheduler_failure"},
		"exit_codes":  {"scheduler_failure"},
		"disabled":    {"scheduler_failure"},
	}
	for _, diagnostic := range result.Diagnostics {
		if diagnostic.Severity != workflow.SeverityWarning || diagnostic.Code != "gitlab.retry.ignored" ||
			diagnostic.Source == "" || diagnostic.Line == 0 || diagnostic.Column == 0 {
			t.Errorf("unexpected diagnostic: %#v", diagnostic)
			continue
		}
		reasons := wantWarnings[diagnostic.JobID]
		if len(reasons) == 0 || !strings.Contains(diagnostic.Message, fmt.Sprintf("%q", reasons[0])) {
			t.Errorf("unexpected warning: %#v", diagnostic)
			continue
		}
		wantWarnings[diagnostic.JobID] = reasons[1:]
	}
	for job, reasons := range wantWarnings {
		if len(reasons) != 0 {
			t.Errorf("%s: missing warnings for %v", job, reasons)
		}
	}
	tests := []struct {
		id      string
		retries int
		policy  *workflow.RetryPolicy
	}{
		{"interrupted", 0, nil},
		{"api", 0, nil},
		{"hosted", 0, nil},
		{"unknown", 0, nil},
		{"combined", 1, &workflow.RetryPolicy{When: []workflow.FailureKind{workflow.FailureScript, workflow.FailureRunnerSystem}}},
		{"exit_codes", 1, &workflow.RetryPolicy{ExitCodes: []int{17}}},
		{"disabled", 0, nil},
	}
	for _, test := range tests {
		job, ok := result.Workflow.Job(test.id)
		if !ok {
			t.Errorf("%s: job missing", test.id)
			continue
		}
		if job.Retries != test.retries || !reflect.DeepEqual(job.RetryPolicy, test.policy) {
			t.Errorf("%s retries = %d, policy = %#v", test.id, job.Retries, job.RetryPolicy)
		}
	}
}

func TestManualConfirmationDoesNotImposeAnUnspecifiedLengthLimit(t *testing.T) {
	root := t.TempDir()
	message := strings.Repeat("x", 300)
	write(t, root, ".gitlab-ci.yml", "job:\n  script: echo x\n  when: manual\n  manual_confirmation: "+message+"\n")
	result := load(t, root, ".gitlab-ci.yml")
	job, ok := result.Workflow.Job("job")
	if len(result.Diagnostics) != 0 || !ok || job.ManualConfirmation != message {
		t.Fatalf("manual confirmation length %d: diagnostics=%#v job=%#v found=%t", len(message), result.Diagnostics, job, ok)
	}
}

func TestWorkflowRuleAutoCancelUsesDefaultsForUnspecifiedSettings(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `workflow:
  rules:
    - when: always
      auto_cancel:
        on_job_failure: all
job:
  script: echo x
`)
	result := load(t, root, ".gitlab-ci.yml")
	policy := result.Workflow.Policies().AutoCancel
	if len(result.Diagnostics) != 0 ||
		policy.OnNewCommit != workflow.AutoCancelConservative ||
		policy.OnJobFailure != workflow.AutoCancelOnJobFailureAll {
		t.Fatalf("rule auto_cancel = %#v, diagnostics=%#v", policy, result.Diagnostics)
	}
}
