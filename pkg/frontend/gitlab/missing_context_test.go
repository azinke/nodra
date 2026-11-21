package gitlab_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestMissingRuleContextAcrossJobs(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `first:
  script: echo "$CI_PROJECT_SCRIPT_ONLY"
  rules:
    - if: '$CI_PIPELINE_SOURCE == "push" && $CI_COMMIT_BRANCH == "main"'
    - if: '$CI_MERGE_REQUEST_IID'
      changes: [somewhere]
    - if: '$CI_PROJECT_PATH'
    - when: always
    - if: '$CI_COMMIT_UNREACHABLE'
second:
  script: echo ok
  only:
    variables: ['$CI_DEFAULT_BRANCH', '$CI_COMMIT_BRANCH']
  except:
    variables: ['$CI_OPEN_MERGE_REQUESTS']
third:
  script: echo ok
  rules:
    - if: '$CUSTOM_UNSET == null'
    - if: '$CI_COMMIT_UNREACHABLE'
`)
	result := loadWithRequest(t, root, engine.LoadRequest{})
	want := []string{"CI_COMMIT_BRANCH", "CI_DEFAULT_BRANCH", "CI_MERGE_REQUEST_IID", "CI_OPEN_MERGE_REQUESTS", "CI_PIPELINE_SOURCE", "CI_PROJECT_PATH"}
	if len(result.Diagnostics) != 2 || !reflect.DeepEqual(result.Diagnostics[0].MissingVariables(), want) {
		t.Fatalf("diagnostics = %#v, want missing %v", result.Diagnostics, want)
	}
	data, err := json.Marshal(result.Diagnostics[0])
	if err != nil || !strings.Contains(string(data), `"missing_variables":["CI_COMMIT_BRANCH"`) {
		t.Fatalf("diagnostic JSON = %s, %v", data, err)
	}
}

func TestRuleFirstMatchAndPreviouslyAllowedUndefinedVariables(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `job:
  script: echo "$CI_PROJECT_SCRIPT_ONLY"
  rules:
    - if: '$CUSTOM_UNSET == null && $CI_COMMIT_BRANCH == ""'
      variables: {CHOSEN: first}
    - if: '$CI_PROJECT_PATH'
      variables: {CHOSEN: second}
`)
	result := loadWithRequest(t, root, engine.LoadRequest{Variables: map[string]string{"CI_COMMIT_BRANCH": ""}})
	job, ok := result.Workflow.Job("job")
	if len(result.Diagnostics) != 0 || !ok || job.Action.Env["CHOSEN"] != "first" {
		t.Fatalf("result = %#v; job = %#v", result.Diagnostics, job)
	}
}

func TestMissingWorkflowContextScansKnownJobsWithoutSelectingRules(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `workflow:
  rules:
    - if: '$CI_PIPELINE_SOURCE == "push"'
      variables: {CI_PROJECT_PATH: possibly_defined, SELECTOR: yes}
    - if: '$CI_COMMIT_BRANCH'
    - when: always
job:
  script: echo ok
  rules:
    - if: '$SELECTOR == "yes"'
    - if: '$CI_PROJECT_PATH'
    - if: '$CI_MERGE_REQUEST_IID'
    - when: always
fixed:
  script: echo ok
  variables: {SELECTOR: yes}
  rules:
    - if: '$SELECTOR == "yes"'
    - if: '$CI_COMMIT_UNREACHABLE'
`)
	result := loadWithRequest(t, root, engine.LoadRequest{})
	want := []string{"CI_COMMIT_BRANCH", "CI_MERGE_REQUEST_IID", "CI_PIPELINE_SOURCE"}
	if len(result.Diagnostics) != 2 || !reflect.DeepEqual(result.Diagnostics[0].MissingVariables(), want) {
		t.Fatalf("diagnostics = %#v, want %v", result.Diagnostics, want)
	}
}

func TestMissingIncludeContextDoesNotLoadUncertainIncludes(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `include:
  - local: missing-one.yml
    rules:
      - if: '$CI_COMMIT_BRANCH'
      - if: '$CI_PIPELINE_SOURCE'
  - local: missing-two.yml
    rules:
      - if: '$CI_PROJECT_PATH'
  - local: missing-three.yml
job:
  script: echo ok
`)
	result := loadWithRequest(t, root, engine.LoadRequest{})
	want := []string{"CI_COMMIT_BRANCH", "CI_PIPELINE_SOURCE", "CI_PROJECT_PATH"}
	if len(result.Diagnostics) != 1 || !reflect.DeepEqual(result.Diagnostics[0].MissingVariables(), want) ||
		strings.Contains(result.Diagnostics[0].Message, "matched no files") {
		t.Fatalf("diagnostics = %#v, want %v without include loading", result.Diagnostics, want)
	}
}

func TestMissingContextKeepsUnrelatedErrorsExplicit(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `a:
  script: echo ok
  only:
    variables: ['$CI_COMMIT_BRANCH']
    changes: [file]
b:
  script: echo ok
  rules:
    - if: '$CI_PROJECT_PATH'
`)
	result := loadWithRequest(t, root, engine.LoadRequest{})
	if len(result.Diagnostics) != 2 || !strings.Contains(result.Diagnostics[0].Message, "changed-path context") ||
		!reflect.DeepEqual(result.Diagnostics[0].MissingVariables(), []string{"CI_COMMIT_BRANCH", "CI_PROJECT_PATH"}) ||
		result.Diagnostics[0].Severity != workflow.SeverityError {
		t.Fatalf("diagnostics = %#v", result.Diagnostics)
	}
}

func TestUnrelatedRuleErrorDoesNotHideOtherJobs(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `a:
  script: echo ok
  rules:
    - changes: [file]
b:
  script: echo ok
  rules:
    - if: '$CI_PROJECT_PATH'
`)
	result := loadWithRequest(t, root, engine.LoadRequest{})
	if len(result.Diagnostics) != 2 || !strings.Contains(result.Diagnostics[0].Message, "changed-path context") ||
		!reflect.DeepEqual(result.Diagnostics[1].MissingVariables(), []string{"CI_PROJECT_PATH"}) {
		t.Fatalf("diagnostics = %#v", result.Diagnostics)
	}
}
