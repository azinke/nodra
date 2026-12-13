package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func testCommand(t *testing.T, mode string) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(map[string]any{
		"path": executable,
		"args": []string{"-test.run=^TestCLIProcessHelper$"},
		"env": map[string]string{
			"NODRA_CLI_HELPER": mode,
			"GORACE":           "atexit_sleep_ms=0",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func testSource(t *testing.T, mode string) string {
	t.Helper()
	return fmt.Sprintf(`{"version":1,"jobs":[{"id":"x","command":%s}]}`, testCommand(t, mode))
}

func onlyCommandPreviews(output string) bool {
	for _, line := range strings.Split(strings.TrimSuffix(output, "\n"), "\n") {
		if line != "" && !strings.HasPrefix(line, "$ ") {
			return false
		}
	}
	return true
}

func TestGitLabDuplicateKeysConfiguredByCLI(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte("job:\n  script: echo old\n  script: echo new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	opts := Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(name string) (string, bool) {
			if name == "XDG_STATE_HOME" {
				return filepath.Join(dir, "state"), true
			}
			return "", false
		}}
	execute := func(args ...string) int {
		stdout.Reset()
		stderr.Reset()
		return Execute(context.Background(), args, opts)
	}
	if code := execute("validate", "--format", "json"); code != 2 || !strings.Contains(stdout.String(), "duplicate YAML key") {
		t.Fatalf("strict validation: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	if code := execute("config", "set", "gitlab.allow_duplicate_keys", "true"); code != 0 {
		t.Fatalf("set policy: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	if code := execute("validate", "--format", "json"); code != 0 {
		t.Fatalf("permissive validation: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
}

func TestGitLabFrontendValidationUsesSharedWorkflowAPI(t *testing.T) {
	dir := t.TempDir()
	config := `stages: [build, test]
variables:
  MODE: test
build:
  stage: build
  script:
    - printf 'first-%s\n' "$MODE"
    - printf 'second-%s\n' "$MODE"
    - printf 'stderr-%s\n' "$MODE" >&2
    - printf 'third-%s\n' "$MODE"
test:
  stage: test
  needs: [build]
  script: '[[ -n "${BASH_VERSION:-}" ]] && echo verified'
  after_script: '[[ -n "${BASH_VERSION:-}" ]] && echo "cleanup-$CI_JOB_STATUS"'
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{
		"validate", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json",
	}, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(name string) (string, bool) {
			if name == "PATH" {
				return os.Getenv("PATH"), true
			}
			return "", false
		},
	})
	if code != 0 {
		t.Fatalf("code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"valid":true`) || strings.Contains(stderr.String(), "echo verified") {
		t.Fatalf("GitLab validation result: stdout=%s stderr=%s", stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = Execute(context.Background(), []string{
		"run", "--storage-root", filepath.Join(dir, "state"), "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json",
	}, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(name string) (string, bool) {
			if name == "PATH" {
				return os.Getenv("PATH"), true
			}
			return "", false
		},
	})
	if code != 0 || !strings.Contains(stderr.String(), "verified") || !strings.Contains(stderr.String(), "cleanup-success") {
		t.Fatalf("GitLab run code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), `$ printf 'first-%s\n' "$MODE"`) ||
		!strings.Contains(stderr.String(), "first-test") ||
		!strings.Contains(stderr.String(), `$ printf 'second-%s\n' "$MODE"`) ||
		!strings.Contains(stderr.String(), "second-test") ||
		!strings.Contains(stderr.String(), "$ printf 'stderr-%s\\n' \"$MODE\" >&2") ||
		!strings.Contains(stderr.String(), "stderr-test") ||
		!strings.Contains(stderr.String(), "$ printf 'third-%s\\n' \"$MODE\"") ||
		!strings.Contains(stderr.String(), `$ [[ -n "${BASH_VERSION:-}" ]] && echo verified`) {
		t.Fatalf("command previews missing from live output: %s", stderr.String())
	}
	var response struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || len(response.Data.Jobs) != 2 || len(response.Data.Jobs[0].Attempts) == 0 {
		t.Fatalf("run response = %s, error = %v", stdout.String(), err)
	}
	stdout.Reset()
	stderr.Reset()
	code = Execute(context.Background(), []string{
		"log", "show", response.Data.Jobs[0].Attempts[0].ID, "--storage-root", filepath.Join(dir, "state"),
	}, Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false }})
	wantInterleaved := "$ printf 'first-%s\\n' \"$MODE\"\nfirst-test\n" +
		"$ printf 'second-%s\\n' \"$MODE\"\nsecond-test\n" +
		"$ printf 'stderr-%s\\n' \"$MODE\" >&2\nstderr-test\n" +
		"$ printf 'third-%s\\n' \"$MODE\"\nthird-test\n"
	if code != 0 || !strings.Contains(stdout.String(), wantInterleaved) ||
		strings.Contains(stdout.String(), "NODRA_TRACE") {
		t.Fatalf("saved log code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}

func TestJSONJobCommandPreviewAppearsInSavedLog(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh is unavailable")
	}
	dir := t.TempDir()
	data, err := json.Marshal(map[string]any{
		"version": 1,
		"jobs": []any{map[string]any{"id": "job", "command": map[string]any{
			"path": shell, "args": []string{"-c", "printf 'json-output\\n'"},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	options := Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false }}
	state := filepath.Join(dir, "state")
	code := Execute(context.Background(), []string{"run", "--frontend", "json", "--file", "nod.workflow.json",
		"--storage-root", state, "--format", "json"}, options)
	if code != 0 || !strings.Contains(stderr.String(), "$ "+shell+" -c ") || !strings.Contains(stderr.String(), "json-output") {
		t.Fatalf("run code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var response struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || len(response.Data.Jobs) != 1 || len(response.Data.Jobs[0].Attempts) == 0 {
		t.Fatalf("run response=%s error=%v", stdout.String(), err)
	}
	stdout.Reset()
	stderr.Reset()
	code = Execute(context.Background(), []string{"log", "show", response.Data.Jobs[0].Attempts[0].ID, "--storage-root", state}, options)
	if code != 0 || !strings.Contains(stdout.String(), "$ "+shell+" -c ") || !strings.Contains(stdout.String(), "json-output\n") {
		t.Fatalf("saved log code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}

func TestGitLabValidationReportsSourceLocations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".gitlab-ci.yml")
	if err := os.WriteFile(path, []byte("job:\n  script: echo first\n  script: echo second\n"), 0600); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Execute(context.Background(), []string{
				"validate", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", format,
			}, Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr})
			if code == 0 {
				t.Fatal("invalid configuration succeeded")
			}
			if format == "text" {
				if !strings.Contains(stderr.String(), path+":3:3") || !strings.Contains(stderr.String(), "duplicate YAML key") {
					t.Fatalf("stderr = %q", stderr.String())
				}
			} else {
				var outcome struct {
					Diagnostics []workflow.Diagnostic `json:"diagnostics"`
				}
				if err := json.Unmarshal(stdout.Bytes(), &outcome); err != nil {
					t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
				}
				if len(outcome.Diagnostics) != 1 || outcome.Diagnostics[0].Source != canonical ||
					outcome.Diagnostics[0].Line != 3 || outcome.Diagnostics[0].Column != 3 {
					t.Fatalf("diagnostics = %#v", outcome.Diagnostics)
				}
			}
		})
	}
}

func TestPlanExplainShowsMatchedWorkflowWhen(t *testing.T) {
	dir := t.TempDir()
	config := "workflow:\n  rules:\n    - when: never\njob:\n  script: echo okay\n"
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Execute(context.Background(), []string{
				"plan", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--explain", "job", "--format", format,
			}, Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr})
			if code != 2 {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			if format == "text" {
				if !strings.Contains(stdout.String(), "Rule 1 matched: true\n    when: never\n") {
					t.Fatalf("explanation: stdout=%q stderr=%q", stdout.String(), stderr.String())
				}
				return
			}
			var outcome struct {
				Data struct {
					Explanations []engine.JobExplanation `json:"explanations"`
				} `json:"data"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &outcome); err != nil {
				t.Fatal(err)
			}
			explanations := outcome.Data.Explanations
			if len(explanations) != 1 || explanations[0].Included || explanations[0].JobID != "" || len(explanations[0].Rules) != 1 || !explanations[0].Rules[0].Matched || explanations[0].Rules[0].When != "never" {
				t.Fatalf("explanations: %#v", explanations)
			}
		})
	}
}

func TestGitLabIgnoredRetryDiagnosticVisibility(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".gitlab-ci.yml")
	if err := os.WriteFile(path, []byte("job:\n  script: echo ok\n  retry: {max: 1, when: scheduler_failure}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		command string
		format  string
		flags   []string
		visible bool
	}{
		{name: "validate text", command: "validate", format: "text"},
		{name: "validate all warnings", command: "validate", format: "text", flags: []string{"--warnings=all"}, visible: true},
		{name: "validate json", command: "validate", format: "json", visible: true},
		{name: "run text", command: "run", format: "text", flags: []string{"--simulate"}},
		{name: "run verbose", command: "run", format: "text", flags: []string{"--simulate", "--verbose"}, visible: true},
		{name: "run short verbose", command: "run", format: "text", flags: []string{"--simulate", "-v"}, visible: true},
		{name: "run all warnings", command: "run", format: "text", flags: []string{"--simulate", "--warnings=all"}, visible: true},
		{name: "explicit summary overrides verbose", command: "run", format: "text", flags: []string{"--simulate", "--verbose", "--warnings=summary"}},
		{name: "plan text", command: "plan", format: "text"},
		{name: "plan all warnings", command: "plan", format: "text", flags: []string{"--warnings=all"}, visible: true},
		{name: "run json", command: "run", format: "json", flags: []string{"--simulate"}, visible: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			args := []string{
				test.command, "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", test.format,
				"--storage-root", filepath.Join(t.TempDir(), "state"), "--runners", "",
			}
			code := Execute(context.Background(), append(args, test.flags...), Options{
				Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
			})
			if code != 0 {
				t.Fatalf("code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			if test.format == "text" {
				if !test.visible {
					if !strings.Contains(stderr.String(), "1 warning in 1 group") ||
						!strings.Contains(stderr.String(), "gitlab.retry.ignored") ||
						strings.Contains(stderr.String(), "scheduler_failure") {
						t.Fatalf("summary output did not group the warning: %q", stderr.String())
					}
					return
				}
				if !strings.Contains(stderr.String(), "gitlab.retry.ignored") ||
					!strings.Contains(stderr.String(), "scheduler_failure") ||
					!strings.Contains(stderr.String(), path+":3:3") {
					t.Fatalf("stderr = %q", stderr.String())
				}
			} else {
				var outcome struct {
					Diagnostics []workflow.Diagnostic `json:"diagnostics"`
				}
				if err := json.Unmarshal(stdout.Bytes(), &outcome); err != nil {
					t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
				}
				if len(outcome.Diagnostics) != 1 || outcome.Diagnostics[0].Severity != workflow.SeverityWarning ||
					outcome.Diagnostics[0].Code != "gitlab.retry.ignored" ||
					!strings.Contains(outcome.Diagnostics[0].Message, "scheduler_failure") {
					t.Fatalf("diagnostics = %#v", outcome.Diagnostics)
				}
			}
		})
	}
}

func TestGitLabRunIgnoredRetryReasonDoesNotRetryScriptFailure(t *testing.T) {
	_, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": `ignored:
  script: exit 1
  retry: {max: 2, when: scheduler_failure}
combined:
  script: exit 1
  retry: {max: 2, when: [scheduler_failure, script_failure]}
`,
	})
	code, output, stderr := execute("run", "--no-git-context", "--runners=")
	if code != 1 {
		t.Fatalf("run code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	var result struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatalf("invalid JSON %q: %v", output, err)
	}
	wantAttempts := map[string]int{"ignored": 1, "combined": 3}
	for _, job := range result.Data.Jobs {
		want, ok := wantAttempts[job.JobID]
		if !ok || job.Status != engine.StatusFailed || len(job.Attempts) != want {
			t.Errorf("unexpected job result: %#v", job)
		}
		delete(wantAttempts, job.JobID)
	}
	if len(wantAttempts) != 0 {
		t.Errorf("missing jobs: %v", wantAttempts)
	}
}

func TestGitLabValidationReportsInheritedKeywordLocation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "included.yml")
	if err := os.WriteFile(path, []byte(".base:\n  tags: true\n  script: echo ok\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte("include: included.yml\njob:\n  extends: .base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Execute(context.Background(), []string{
				"validate", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", format,
			}, Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr})
			if code == 0 {
				t.Fatal("invalid configuration succeeded")
			}
			if format == "text" {
				if !strings.Contains(stderr.String(), path+":2:3") {
					t.Fatalf("stderr = %q", stderr.String())
				}
			} else {
				var outcome struct {
					Diagnostics []workflow.Diagnostic `json:"diagnostics"`
				}
				if err := json.Unmarshal(stdout.Bytes(), &outcome); err != nil {
					t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
				}
				if len(outcome.Diagnostics) != 1 || outcome.Diagnostics[0].Source != canonical ||
					outcome.Diagnostics[0].Line != 2 || outcome.Diagnostics[0].Column != 3 {
					t.Fatalf("diagnostics = %#v", outcome.Diagnostics)
				}
			}
		})
	}
}

func TestGitLabValidationReportsInterpolationLocation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".gitlab-ci.yml")
	if err := os.WriteFile(path, []byte("job:\n  script:\n    - 'echo $[[ inputs.missing ]]'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{
		"validate", "--frontend", "gitlab", "--file", ".gitlab-ci.yml",
	}, Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr})
	if code == 0 || !strings.Contains(stderr.String(), path+":3:7") || !strings.Contains(stderr.String(), "not defined") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestGitLabRunExposesRunIDAsPipelineID(t *testing.T) {
	dir := t.TempDir()
	config := "job:\n  script: echo \"pipeline=$CI_PIPELINE_ID\"\n"
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{
		"run", "--storage-root", filepath.Join(dir, "state"), "--frontend", "gitlab", "--shell", "sh", "--file", ".gitlab-ci.yml", "--format", "json",
	}, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(name string) (string, bool) {
			if name == "PATH" {
				return os.Getenv("PATH"), true
			}
			return "", false
		},
	})
	var result struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || code != 0 || result.Data.ID == "" {
		t.Fatalf("code=%d err=%v stdout=%s stderr=%s", code, err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "pipeline="+result.Data.ID) {
		t.Fatalf("CI_PIPELINE_ID differs from run ID %s: stderr=%s", result.Data.ID, stderr.String())
	}
}

func TestGitLabContextFlagsReachRulesEvaluation(t *testing.T) {
	dir := t.TempDir()
	config := `job:
  rules:
    - if: '$CI_PIPELINE_SOURCE == "push" && $CI_COMMIT_REF_NAME == "main"'
      changes:
        paths: ["src/**/*.go"]
        compare_to: base
  script: echo selected
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{
		"validate", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json",
		"--ref", "main", "--event", "push", "--compare-to-changes", "base=src/main.go",
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), args, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code != 0 || !strings.Contains(stdout.String(), `"valid":true`) {
		t.Fatalf("context-enabled validation code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	args = args[:len(args)-2]
	code = Execute(context.Background(), args, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code != 2 || !strings.Contains(stdout.String(), "requires explicit diff context") {
		t.Fatalf("missing diff context code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}

func TestGitLabInputFlagReachesFrontend(t *testing.T) {
	dir := t.TempDir()
	config := `spec:
  inputs:
    job-name:
      type: string
---
"$[[ inputs.job-name ]]":
  script: echo input
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{
		"validate", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json", "--input", "job-name=custom",
	}, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code != 0 || !strings.Contains(stdout.String(), `"jobs":1`) {
		t.Fatalf("input validation code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}

func TestCLIProcessHelper(t *testing.T) {
	switch os.Getenv("NODRA_CLI_HELPER") {
	case "success":
	case "output":
		fmt.Fprintln(os.Stdout, "tool-output")
		fmt.Fprintln(os.Stderr, "tool-error")
	case "output-failure":
		fmt.Fprintln(os.Stdout, "attempt-output")
		os.Exit(7)
	case "failure":
		os.Exit(7)
	case "stderr":
		fmt.Fprintln(os.Stderr, "stream")
	case "sleep":
		time.Sleep(30 * time.Second)
	case "touch":
		if err := os.WriteFile("touched", nil, 0o600); err != nil {
			os.Exit(3)
		}
	case "artifacts":
		for name, mode := range map[string]os.FileMode{"bin/tool": 0o755, "out/nested/result.txt": 0o644} {
			if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				os.Exit(3)
			}
			if err := os.WriteFile(name, []byte(name+"\n"), mode); err != nil {
				os.Exit(3)
			}
		}
	case "verify-artifacts-failure":
		content, err := os.ReadFile("out/nested/result.txt")
		if err != nil || string(content) != "out/nested/result.txt\n" {
			os.Exit(3)
		}
		os.Exit(7)
	default:
		return
	}
	os.Exit(0)
}

func TestVerboseRunKeepsJobOutputAndJobSummary(t *testing.T) {
	for _, flag := range []string{"--verbose", "-v"} {
		code, out, stderr := invocation(t, testSource(t, "output"), "run", flag)
		if code != 0 || !strings.Contains(out, ": success") || !strings.Contains(out, "●  x  Done") ||
			!strings.Contains(stderr, "[x · attempt 1] tool-output") ||
			!strings.Contains(stderr, "[x · attempt 1] tool-error") ||
			strings.Contains(out+stderr, "\x1b") {
			t.Fatalf("%s: code=%d stdout=%q stderr=%q", flag, code, out, stderr)
		}
	}
	code, out, stderr := invocation(t, testSource(t, "output"), "run", "--verbose", "--format", "json")
	document(t, out, code)
	lines := strings.SplitN(stderr, "\n", 2)
	if code != 0 || len(lines) != 2 || !strings.HasPrefix(lines[0], "$ ") ||
		lines[1] != "tool-output\ntool-error\n" && lines[1] != "tool-error\ntool-output\n" {
		t.Fatalf("verbose changed JSON streams: code=%d stdout=%q stderr=%q", code, out, stderr)
	}
}

func invocation(t *testing.T, content string, args ...string) (int, string, string) {
	t.Helper()
	dir := t.TempDir()
	if content != "" {
		if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), append([]string{"--storage-root", filepath.Join(dir, "state")}, args...), Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	return code, stdout.String(), stderr.String()
}

func document(t *testing.T, output string, code int) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(output))
	var doc map[string]any
	if err := decoder.Decode(&doc); err != nil {
		t.Fatalf("not JSON: %q (%v)", output, err)
	}
	if doc["version"] != float64(1) || doc["exit_code"] != float64(code) {
		t.Fatalf("wrong envelope: %v", doc)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		t.Fatalf("extra stdout: %q (%v)", output, err)
	}
	return doc
}

func TestJSONCommandsAndFailures(t *testing.T) {
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"build","command":%s}]}`, testCommand(t, "output"))
	for _, operation := range []string{"validate", "plan", "run"} {
		t.Run(operation, func(t *testing.T) {
			code, out, stderr := invocation(t, source, operation, "--format", "json")
			if code != 0 {
				t.Fatalf("code=%d stdout=%s stderr=%s", code, out, stderr)
			}
			document(t, out, code)
			if strings.Contains(out, "tool-output\n") || strings.Contains(out, "\x1b") {
				t.Fatalf("job output contaminated stdout: %q", out)
			}
			if operation == "run" && (!strings.Contains(stderr, "tool-output") || !strings.Contains(stderr, "tool-error")) {
				t.Fatalf("missing routed streams: %q", stderr)
			}
			if operation != "run" && strings.Contains(stderr, "tool-output") {
				t.Fatal("validation/planning executed command")
			}
		})
	}
	for _, test := range []struct {
		source string
		args   []string
		code   int
	}{
		{source, []string{"run", "unknown", "--format", "json"}, 2},
		{source, []string{"run", "--concurrency=-1", "--format", "json"}, 2},
		{source, []string{"run", "--approve", "build", "--format", "json"}, 2},
		{testSource(t, "failure"), []string{"run", "--format", "json"}, 1},
		{fmt.Sprintf(`{"version":1,"jobs":[{"id":"x","command":%s,"manual":true}]}`, testCommand(t, "success")), []string{"run", "--format", "json"}, 1},
		{`{"version":1,"jobs":[{"id":"x","command":{"path":"nod-command-does-not-exist"}}]}`, []string{"plan", "--format", "json"}, 2},
		{`{"version":1,"jobs":[]}`, []string{"validate", "--format", "json"}, 2},
		{"", []string{"run", "--format", "json"}, 3},
		{"", []string{"unknown", "--format", "json"}, 2},
		{"", []string{"help", "unknown", "--format", "json"}, 2},
		{"", []string{"config", "set", "unknown", "x", "--format", "json"}, 2},
	} {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			code, out, stderr := invocation(t, test.source, test.args...)
			if code != test.code {
				t.Fatalf("code=%d want=%d out=%s err=%s", code, test.code, out, stderr)
			}
			document(t, out, code)
		})
	}
}

func TestCommandResultsUseSelectedFormat(t *testing.T) {
	source := fmt.Sprintf(`{"version":1,"name":"Release","jobs":[{"id":"build","command":%s}]}`, testCommand(t, "output"))
	for _, command := range []struct {
		name     string
		args     []string
		text     []string
		jsonKeys []string
	}{
		{"validate", []string{"validate"}, []string{"release", "1"}, []string{"valid", "jobs", "sources", "name"}},
		{"plan", []string{"plan"}, []string{"release", "build", "local"}, []string{"jobs", "sources", "name"}},
		{"config list", []string{"config", "list"}, []string{"concurrency", "format", "text"}, []string{"settings"}},
		{"config set", []string{"config", "set", "concurrency", "4"}, []string{"concurrency", "4"}, []string{"key", "value", "updated", "effective"}},
		{"secret list", []string{"secret", "list"}, []string{"secret", "default"}, []string{"scope", "secrets"}},
		{"runner leases", []string{"runners", "leases"}, []string{"no"}, []string{"leases"}},
		{"cache remove", []string{"cache", "remove", "not-present", "--yes"}, []string{"not-present"}, []string{"key", "removed"}},
		{"workspace prune", []string{"workspace", "prune"}, []string{"workspace", "0"}, []string{"removed_runs", "kept_workspaces"}},
		{"version", []string{"version"}, []string{"version", "1"}, []string{"application_version", "schema_version"}},
		{"version flag", []string{"--version"}, []string{"version", "1"}, []string{"application_version", "schema_version"}},
	} {
		t.Run(command.name, func(t *testing.T) {
			if command.name == "runner leases" && runtime.GOOS != "linux" {
				t.Skip("runner pool filesystem is supported only on Linux")
			}
			for _, format := range []struct {
				name string
				env  string
				flag string
				json bool
			}{
				{name: "default text"},
				{name: "JSON option", flag: "json", json: true},
				{name: "JSON environment", env: "json", json: true},
				{name: "text option overrides JSON environment", env: "json", flag: "text"},
			} {
				t.Run(format.name, func(t *testing.T) {
					dir := t.TempDir()
					if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(source), 0600); err != nil {
						t.Fatal(err)
					}
					args := append([]string{"--storage-root", filepath.Join(dir, "state")}, command.args...)
					if format.flag != "" {
						args = append(args, "--format", format.flag)
					}
					var stdout, stderr bytes.Buffer
					code := Execute(context.Background(), args, Options{
						Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"),
						Stdout: &stdout, Stderr: &stderr,
						LookupEnv: func(name string) (string, bool) {
							switch name {
							case "XDG_STATE_HOME":
								return filepath.Join(dir, "state-home"), true
							case "NOD_FORMAT":
								return format.env, format.env != ""
							}
							return "", false
						},
					})
					output := stdout.String()
					if code != 0 || stderr.Len() != 0 {
						t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr.String())
					}
					if strings.Contains(output, "tool-output") || strings.Contains(output, "\x1b") {
						t.Fatalf("result contains job output or controls: %q", output)
					}
					if format.json {
						data := document(t, output, code)["data"].(map[string]any)
						for _, key := range command.jsonKeys {
							if _, exists := data[key]; !exists {
								t.Errorf("JSON result missing %q: %s", key, output)
							}
						}
					} else {
						if json.Valid(stdout.Bytes()) {
							t.Fatalf("text result is JSON: %s", output)
						}
						for _, value := range command.text {
							if !strings.Contains(strings.ToLower(output), value) {
								t.Errorf("text result missing %q: %s", value, output)
							}
						}
					}
				})
			}
		})
	}
}

func TestPlanNamesOnlyShowsSelectedJobsAndStages(t *testing.T) {
	source := `stages: [compile, verify]
build:
  stage: compile
  script: echo build
integration:
  stage: verify
  script: echo integration
`

	code, output, stderr := invocation(t, source, "plan", "--frontend", "gitlab", "--file", "nod.workflow.json", "--names")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
	}
	if !strings.Contains(output, "integration") || !strings.Contains(output, "verify") ||
		!strings.Contains(output, "build") || !strings.Contains(output, "compile") ||
		strings.Contains(output, "Backend") {
		t.Fatalf("unexpected names output: %s", output)
	}

	jsonSource := fmt.Sprintf(`{"version":1,"jobs":[{"id":"build","command":%s},{"id":"selected","command":%s}]}`,
		testCommand(t, "success"), testCommand(t, "success"))
	code, output, stderr = invocation(t, jsonSource, "plan", "selected", "--names")
	if code != 0 || stderr != "" || !strings.Contains(output, "selected") ||
		strings.Contains(output, "build") || strings.Contains(output, "Backend") {
		t.Fatalf("unexpected selected names output: code=%d output=%s stderr=%s", code, output, stderr)
	}

	code, output, stderr = invocation(t, source, "plan", "--frontend", "gitlab", "--file", "nod.workflow.json", "--names", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("JSON code=%d output=%s stderr=%s", code, output, stderr)
	}
	data := document(t, output, code)["data"].(map[string]any)
	jobs := data["jobs"].([]any)
	if len(jobs) != 2 || jobs[0].(map[string]any)["name"] != "build" ||
		jobs[0].(map[string]any)["stage"] != "compile" ||
		jobs[1].(map[string]any)["name"] != "integration" ||
		jobs[1].(map[string]any)["stage"] != "verify" {
		t.Fatalf("unexpected names JSON: %#v", data)
	}

	for _, incompatible := range [][]string{{"--merged"}, {"--explain", "build"}} {
		args := append([]string{"plan", "--frontend", "gitlab", "--file", "nod.workflow.json", "--names"}, incompatible...)
		code, output, stderr := invocation(t, source, args...)
		if code != 2 || !strings.Contains(stderr, "--names cannot be combined") {
			t.Errorf("incompatible flags %v: code=%d output=%s stderr=%s", incompatible, code, output, stderr)
		}
	}
}

func TestCLIPropagatesWorkflowMetadataWithoutRuntimeValues(t *testing.T) {
	source := fmt.Sprintf(`{"version":1,"name":"Release","variables":{
		"TARGET":{"description":"Deployment destination","options":["staging","production"],"expand":false}
	},"jobs":[{"id":"build","description":"Compile the application","command":%s}]}`, testCommand(t, "success"))
	for _, operation := range []string{"validate", "plan", "run"} {
		t.Run(operation, func(t *testing.T) {
			code, output, stderr := invocation(t, source, operation, "--env", "PRIVATE=runtime-value", "--format", "json")
			if code != 0 {
				t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
			}
			doc := document(t, output, code)
			data := doc["data"].(map[string]any)
			workflowName := data["name"]
			if operation == "run" {
				workflowName = data["workflow_name"]
			}
			if workflowName != "Release" {
				t.Fatalf("workflow name missing: %#v", data)
			}
			variables := data["variables"].([]any)
			variable := variables[0].(map[string]any)
			if variable["name"] != "TARGET" || variable["description"] != "Deployment destination" ||
				variable["expand"] != false {
				t.Fatalf("variable metadata missing: %#v", variable)
			}
			switch operation {
			case "plan":
				job := data["jobs"].([]any)[0].(map[string]any)["job"].(map[string]any)
				if job["description"] != "Compile the application" {
					t.Fatalf("planned job description missing: %#v", job)
				}
			case "run":
				if data["workflow_name"] != "Release" ||
					data["jobs"].([]any)[0].(map[string]any)["description"] != "Compile the application" {
					t.Fatalf("run metadata missing: %#v", data)
				}
			}
			if strings.Contains(output, "runtime-value") {
				t.Fatalf("runtime variable copied into output metadata: %s", output)
			}
		})
	}
}

func TestWorkflowTextPreservesMetadataWithoutRuntimeValues(t *testing.T) {
	source := fmt.Sprintf(`{"version":1,"name":"Release","variables":{
		"TARGET":{"description":"Deployment destination","options":["staging","production"],"expand":false}
	},"jobs":[{"id":"build","description":"Compile the application","command":%s}]}`, testCommand(t, "output"))
	for _, operation := range []string{"validate", "plan"} {
		t.Run(operation, func(t *testing.T) {
			code, output, stderr := invocation(t, source, operation, "--env", "PRIVATE=runtime-value")
			if code != 0 || stderr != "" || json.Valid([]byte(output)) {
				t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
			}
			for _, value := range []string{"Release", "TARGET", "Deployment destination", "staging", "production", "false"} {
				if !strings.Contains(output, value) {
					t.Errorf("text metadata missing %q: %s", value, output)
				}
			}
			if operation == "plan" && !strings.Contains(output, "Compile the application") {
				t.Errorf("planned job description missing: %s", output)
			}
			if strings.Contains(output, "runtime-value") || strings.Contains(output+stderr, "tool-output") {
				t.Fatalf("planning/validation exposed runtime data or executed a job: %s %s", output, stderr)
			}
		})
	}
}

func TestSelectionClosureAndManualApproval(t *testing.T) {
	source := fmt.Sprintf(`{"version":1,"jobs":[
		{"id":"build","command":%s},
		{"id":"test","command":%s,"dependencies":[{"job":"build"}],"manual":true},
		{"id":"unrelated","command":%s}
	]}`, testCommand(t, "success"), testCommand(t, "success"), testCommand(t, "failure"))
	code, out, err := invocation(t, source, "run", "test", "--approve", "test", "--format", "json")
	if code != 0 {
		t.Fatalf("code=%d out=%s err=%s", code, out, err)
	}
	doc := document(t, out, code)
	jobs := doc["data"].(map[string]any)["jobs"].([]any)
	if len(jobs) != 2 {
		t.Fatalf("selection did not preserve closure: %v", jobs)
	}
}

func TestManualApprovalPreservesLiteralJobID(t *testing.T) {
	code, out, stderr := invocation(t,
		fmt.Sprintf(`{"version":1,"jobs":[{"id":"review,deploy","command":%s,"manual":true}]}`, testCommand(t, "success")),
		"run", "review,deploy", "--approve", "review,deploy", "--format", "json")
	if code != 0 {
		t.Fatalf("literal approval failed: code=%d out=%s err=%s", code, out, stderr)
	}
	document(t, out, code)
}

func TestConfigAndHelpJSON(t *testing.T) {
	for _, args := range [][]string{
		{"config", "list", "--format", "json"},
		{"--help", "--format", "json"},
		{"run", "--help", "--format", "json"},
		{"help", "run", "--format", "json"},
		{"version", "--format", "json"},
	} {
		code, out, stderr := invocation(t, "", args...)
		if code != 0 {
			t.Fatalf("code=%d out=%s err=%s", code, out, stderr)
		}
		document(t, out, code)
	}
}

func TestSettingsFailureKeepsConfiguredJSONFormat(t *testing.T) {
	for _, project := range []string{"version: 1\nconcurrency: -1\n", "version: 1\nunknown: true\n"} {
		dir := t.TempDir()
		userConfig := filepath.Join(dir, "user.yaml")
		if err := os.WriteFile(userConfig, []byte("version: 1\nformat: json\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".nod.yaml"), []byte(project), 0600); err != nil {
			t.Fatal(err)
		}
		var stdout bytes.Buffer
		code := Execute(context.Background(), []string{"config", "list"}, Options{
			Dir: dir, UserConfig: userConfig, Stdout: &stdout, Stderr: io.Discard,
			LookupEnv: func(string) (string, bool) { return "", false },
		})
		if code != 2 {
			t.Fatalf("settings failure code=%d output=%s", code, stdout.String())
		}
		document(t, stdout.String(), code)
	}
}

func TestCLIInterruptedRun(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(testSource(t, "sleep")), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(150*time.Millisecond, cancel)
	defer timer.Stop()
	defer cancel()
	var stdout, stderr bytes.Buffer
	start := time.Now()
	code := Execute(ctx, []string{"run", "--storage-root", filepath.Join(dir, "state"), "--format", "json", "--grace-period", "100ms"}, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code != 130 || time.Since(start) > 2*time.Second {
		t.Fatalf("interrupted code=%d duration=%v output=%s error=%s", code, time.Since(start), stdout.String(), stderr.String())
	}
	document(t, stdout.String(), code)
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken output") }

func TestCLIOutputFailure(t *testing.T) {
	code := Execute(context.Background(), []string{"config", "list"}, Options{
		Dir: t.TempDir(), UserConfig: filepath.Join(t.TempDir(), "missing"),
		Stdout: failingWriter{}, Stderr: io.Discard, LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code != 3 {
		t.Fatalf("output failure exit=%d", code)
	}
}

func TestStderrFailureStillProducesJSONDocument(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"),
		[]byte(testSource(t, "stderr")), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	code := Execute(context.Background(), []string{"run", "--storage-root", filepath.Join(dir, "state"), "--format", "json"}, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "missing"), Stdout: &stdout, Stderr: failingWriter{},
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code != 3 {
		t.Fatalf("stderr failure code=%d output=%s", code, stdout.String())
	}
	document(t, stdout.String(), code)
}

type programmaticFrontend struct{ command workflow.Command }

func (frontend programmaticFrontend) Load(context.Context, engine.LoadRequest) (engine.LoadResult, error) {
	graph, err := workflow.New([]workflow.Job{{ID: "custom", Action: frontend.command}})
	return engine.LoadResult{Workflow: graph}, err
}

func TestDefaultWorkflowFollowsSelectedWorkspace(t *testing.T) {
	dir, workspace := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "nod.workflow.json"),
		[]byte(testSource(t, "success")), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	code := Execute(context.Background(), []string{"run", "--storage-root", filepath.Join(dir, "state"), "--workspace", workspace, "--format", "json"}, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "missing"), Stdout: &stdout, Stderr: io.Discard,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code != 0 {
		t.Fatalf("default source did not follow workspace: code=%d output=%s", code, stdout.String())
	}
	document(t, stdout.String(), code)
}

func TestCLIFrontendBindingIsPerInvocation(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var stdout bytes.Buffer
	code := Execute(context.Background(), []string{"run", "--storage-root", filepath.Join(dir, "state"), "--frontend", "custom", "--format", "json"}, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: io.Discard,
		LookupEnv: func(string) (string, bool) { return "", false },
		Frontends: map[string]engine.Frontend{"custom": programmaticFrontend{command: workflow.Command{
			Path: executable, Args: []string{"-test.run=^TestCLIProcessHelper$"},
			Env: map[string]string{"NODRA_CLI_HELPER": "success", "GORACE": "atexit_sleep_ms=0"},
		}}},
	})
	if code != 0 {
		t.Fatalf("custom frontend code=%d output=%s", code, stdout.String())
	}
	document(t, stdout.String(), code)
	code, out, _ := invocation(t, "", "run", "--frontend", "custom", "--format", "json")
	if code != 2 {
		t.Fatalf("frontend binding leaked between CLI instances: code=%d output=%s", code, out)
	}
}

func TestIsolatedRunLeavesWorkspaceUntouchedAndSharedRunDoesNot(t *testing.T) {
	for _, test := range []struct {
		isolation string
		touched   bool
	}{{"isolated", false}, {"shared", true}} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(testSource(t, "touch")), 0o600); err != nil {
			t.Fatal(err)
		}
		var stdout bytes.Buffer
		code := Execute(context.Background(), []string{
			"run", "--storage-root", filepath.Join(dir, "state"), "--isolation", test.isolation, "--format", "json",
		}, Options{
			Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: io.Discard,
			LookupEnv: func(string) (string, bool) { return "", false },
		})
		document(t, stdout.String(), code)
		if code != 0 {
			t.Fatalf("%s: code=%d output=%s", test.isolation, code, stdout.String())
		}
		if _, err := os.Stat(filepath.Join(dir, "touched")); (err == nil) != test.touched {
			t.Fatalf("%s: workspace touched = %v, want %v", test.isolation, err == nil, test.touched)
		}
		entries, err := os.ReadDir(filepath.Join(dir, "state", "workspaces"))
		// Only the scratch root marker may remain.
		entries = slices.DeleteFunc(entries, func(entry os.DirEntry) bool { return entry.Name() == ".nod-workspaces" })
		if err != nil && !errors.Is(err, os.ErrNotExist) || len(entries) != 0 {
			t.Fatalf("%s: scratch workspaces left behind: %v, %v", test.isolation, entries, err)
		}
	}
}

func TestWorkspacePruneReportsRemovedRuns(t *testing.T) {
	code, out, _ := invocation(t, "", "workspace", "prune", "--format", "json")
	doc := document(t, out, code)
	data, ok := doc["data"].(map[string]any)
	if code != 0 || !ok || data["removed_runs"] == nil && data["kept_workspaces"] == nil {
		t.Fatalf("prune = %d %v", code, doc)
	}
}
