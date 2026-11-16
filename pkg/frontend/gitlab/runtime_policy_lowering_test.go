package gitlab_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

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
	for _, id := range []string{"matrix[OS-linux]", "matrix[OS-mac]"} {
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
		"hosted retry category": `job:
  script: echo x
  retry: {max: 1, when: [api_failure]}
`,
		"unsupported retry category at zero max": `job:
  script: echo x
  retry: {max: 0, when: [api_failure]}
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
