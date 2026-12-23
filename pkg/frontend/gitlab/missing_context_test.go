package gitlab_test

import (
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestWorkflowOpenMergeRequests(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `workflow:
  rules:
    - if: '$CI_PIPELINE_SOURCE == "merge_request_event"'
      variables: {SELECTED: merge_request}
    - if: '$CI_COMMIT_BRANCH && $CI_OPEN_MERGE_REQUESTS && $CI_PIPELINE_SOURCE == "push"'
      when: never
    - if: '$CI_COMMIT_BRANCH'
      variables: {SELECTED: branch}
job:
  script: echo ok
  rules:
    - when: always
`)
	tests := []struct {
		name      string
		variables map[string]string
		selected  string
		excluded  bool
	}{
		{"branch with undefined open merge requests", map[string]string{"CI_COMMIT_BRANCH": "main", "CI_PIPELINE_SOURCE": "push"}, "branch", false},
		{"branch with empty open merge requests", map[string]string{"CI_COMMIT_BRANCH": "main", "CI_OPEN_MERGE_REQUESTS": "", "CI_PIPELINE_SOURCE": "push"}, "branch", false},
		{"branch with open merge requests", map[string]string{"CI_COMMIT_BRANCH": "main", "CI_OPEN_MERGE_REQUESTS": "group/project!1", "CI_PIPELINE_SOURCE": "push"}, "", true},
		{"merge request first match", map[string]string{"CI_PIPELINE_SOURCE": "merge_request_event", "CI_COMMIT_BRANCH": "main", "CI_OPEN_MERGE_REQUESTS": "group/project!1"}, "merge_request", false},
		{"undefined branch", nil, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := loadWithRequest(t, root, engine.LoadRequest{Variables: tt.variables})
			if tt.excluded {
				if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.workflow.excluded" {
					t.Fatalf("diagnostics = %#v", result.Diagnostics)
				}
				return
			}
			if len(result.Diagnostics) != 0 {
				t.Fatal(result.Diagnostics)
			}
			job, ok := result.Workflow.Job("job")
			if !ok || job.Action.Env["SELECTED"] != tt.selected {
				t.Fatalf("job = %#v, want selected %q", job, tt.selected)
			}
		})
	}
}

func TestUndefinedAndEmptyInIncludeJobAndLegacyRules(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `include:
  - local: absent.yml
    rules:
      - if: '$CI_PROJECT_PATH == ""'
  - local: included.yml
    rules:
      - if: '$CI_PROJECT_PATH == null'
      - when: never
job:
  script: echo ok
  rules:
    - if: '$CI_COMMIT_BRANCH == ""'
      variables: {SELECTED: empty}
    - if: '$CI_COMMIT_BRANCH == null && $CI_PROJECT_PATH != ""'
      variables: {SELECTED: undefined}
    - when: never
legacy:
  script: echo ok
  only:
    variables: ['$CI_MERGE_REQUEST_IID == null']
  except:
    variables: ['$CI_OPEN_MERGE_REQUESTS']
`)
	write(t, root, "included.yml", "included:\n  script: echo included\n")
	tests := []struct {
		name      string
		variables map[string]string
		selected  string
		included  bool
		legacy    bool
	}{
		{"undefined", nil, "undefined", true, true},
		{"defined empty branch", map[string]string{"CI_COMMIT_BRANCH": ""}, "empty", true, true},
		{"defined merge request", map[string]string{"CI_MERGE_REQUEST_IID": "1"}, "undefined", true, false},
		{"empty merge request", map[string]string{"CI_MERGE_REQUEST_IID": ""}, "undefined", true, false},
		{"open merge request", map[string]string{"CI_OPEN_MERGE_REQUESTS": "1"}, "undefined", true, false},
		{"defined project", map[string]string{"CI_PROJECT_PATH": "group/project"}, "undefined", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := loadWithRequest(t, root, engine.LoadRequest{Variables: tt.variables})
			if len(result.Diagnostics) != 0 {
				t.Fatal(result.Diagnostics)
			}
			job, ok := result.Workflow.Job("job")
			if !ok || job.Action.Env["SELECTED"] != tt.selected {
				t.Fatalf("job = %#v, want selected %q", job, tt.selected)
			}
			if _, ok := result.Workflow.Job("included"); ok != tt.included {
				t.Errorf("included job exists = %v, want %v", ok, tt.included)
			}
			if _, ok := result.Workflow.Job("legacy"); ok != tt.legacy {
				t.Errorf("legacy job exists = %v, want %v", ok, tt.legacy)
			}
		})
	}
}

func TestIncludeRuleUndefinedAndDefinedEmpty(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `include:
  - local: null.yml
    rules:
      - if: '$CI_PROJECT_PATH == null'
  - local: empty.yml
    rules:
      - if: '$CI_PROJECT_PATH == ""'
job: {script: echo ok}
`)
	write(t, root, "null.yml", "null_job: {script: echo null}\n")
	write(t, root, "empty.yml", "empty_job: {script: echo empty}\n")
	for _, tt := range []struct {
		name      string
		variables map[string]string
		nullJob   bool
		emptyJob  bool
	}{
		{"undefined", nil, true, false},
		{"empty", map[string]string{"CI_PROJECT_PATH": ""}, false, true},
		{"nonempty", map[string]string{"CI_PROJECT_PATH": "group/project"}, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := loadWithRequest(t, root, engine.LoadRequest{Variables: tt.variables})
			if len(result.Diagnostics) != 0 {
				t.Fatal(result.Diagnostics)
			}
			_, nullJob := result.Workflow.Job("null_job")
			_, emptyJob := result.Workflow.Job("empty_job")
			if nullJob != tt.nullJob || emptyJob != tt.emptyJob {
				t.Fatalf("null job = %v, empty job = %v", nullJob, emptyJob)
			}
		})
	}
}

func TestRuleChangesStillRequiresContext(t *testing.T) {
	tests := []struct {
		name, config, message string
	}{
		{"include", "include:\n  - local: absent.yml\n    rules:\n      - if: '$CI_PROJECT_PATH == null'\n        changes: [file]\njob: {script: echo ok}\n", "changed-path context"},
		{"workflow", "workflow:\n  rules:\n    - if: '$CI_PROJECT_PATH == null'\n      changes: {paths: [file], compare_to: main}\njob: {script: echo ok}\n", "diff context"},
		{"job", "job:\n  script: echo ok\n  rules:\n    - if: '$CI_PROJECT_PATH == null'\n      changes: [file]\n", "changed-path context"},
		{"legacy", "job:\n  script: echo ok\n  only:\n    variables: ['$CI_PROJECT_PATH == null']\n    changes: [file]\n", "changed-path context"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", tt.config)
			result := loadWithRequest(t, root, engine.LoadRequest{})
			if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, tt.message) {
				t.Fatalf("diagnostics = %#v, want %q", result.Diagnostics, tt.message)
			}
		})
	}
}

func TestRuleFirstMatchSkipsUnavailableChanges(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `job:
  script: echo ok
  rules:
    - if: '$CI_COMMIT_BRANCH == null'
      variables: {CHOSEN: first}
    - changes: [file]
`)
	result := loadWithRequest(t, root, engine.LoadRequest{})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, ok := result.Workflow.Job("job")
	if !ok || job.Action.Env["CHOSEN"] != "first" {
		t.Fatalf("job = %#v", job)
	}
}

func TestExpressionVariablesInWorkflowIncludeAndJobRules(t *testing.T) {
	root := t.TempDir()
	write(t, root, "included.yml", "included: {script: echo ok}\n")
	write(t, root, ".gitlab-ci.yml", `include:
  - local: included.yml
    rules:
      - if: '$FLAG && $BRANCH =~ $PATTERN'
variables:
  RELEASE: '/^release\/.*$/'
workflow:
  rules:
    - if: '$FLAG && $BRANCH =~ $PATTERN'
matched:
  script: echo ok
  rules:
    - if: '$FLAG && $BRANCH !~ $RELEASE'
unmatched:
  script: echo ok
  rules:
    - if: '$BRANCH =~ $RELEASE'
legacy:
  script: echo ok
  only: {variables: ['$FLAG && $BRANCH =~ $PATTERN']}
`)
	result := loadWithRequest(t, root, engine.LoadRequest{Variables: map[string]string{
		"FLAG": "false", "BRANCH": "feat/login", "PATTERN": "/^feat.*/",
	}})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	for name, want := range map[string]bool{"included": true, "matched": true, "unmatched": false, "legacy": true} {
		if _, ok := result.Workflow.Job(name); ok != want {
			t.Errorf("job %q selected = %v, want %v", name, ok, want)
		}
	}
}
