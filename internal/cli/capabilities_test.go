package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func capabilityFixture(t *testing.T, files map[string]string) (string, func(...string) (int, []byte, string)) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("requires a POSIX shell")
	}
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, func(args ...string) (int, []byte, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		args = append(args, "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json", "--storage-root", filepath.Join(dir, "state"))
		code := Execute(context.Background(), args, Options{
			Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
			LookupEnv: func(name string) (string, bool) {
				if name == "PATH" {
					return os.Getenv(name), true
				}
				return "", false
			},
		})
		return code, append([]byte(nil), stdout.Bytes()...), stderr.String()
	}
}

func TestCLIRunnersStepsCoverageAndDeferredHooks(t *testing.T) {
	dir, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": `job:
  tags: [shell]
  hooks:
    pre_get_sources_script:
      - test ! -e source.txt
      - echo hook-ran > hook.txt
  coverage: '/Coverage:\s+([0-9.]+)%/'
  environment: {name: review/local, url: "https://example.test"}
  run:
    - name: first
      script: test -f source.txt && test -f hook.txt && echo first-step
    - name: second
      script: 'echo "Coverage: 87.5%"'
`,
		"source.txt":   "materialized after the hook",
		"runners.yaml": "runners:\n  shell:\n    executor: auto\n    tags: [shell]\n    concurrency: 1\n    queue_timeout: 5s\n",
	})
	for _, operation := range []string{"validate", "plan", "graph"} {
		code, output, stderr := execute(operation, "--runners", "runners.yaml")
		if code != 0 {
			t.Fatalf("%s: code=%d output=%s stderr=%s", operation, code, output, stderr)
		}
		if _, err := os.Stat(filepath.Join(dir, "hook.txt")); !os.IsNotExist(err) {
			t.Fatal("planning executed a hook")
		}
		if operation == "plan" && !bytes.Contains(output, []byte(`"runner":"shell"`)) {
			t.Fatalf("runner placement absent: %s", output)
		}
	}
	code, output, stderr := execute("run", "--runners", "runners.yaml", "--concurrency", "1")
	if code != 0 || !strings.Contains(stderr, "first-step") || !bytes.Contains(output, []byte(`"coverage":87.5`)) ||
		!bytes.Contains(output, []byte(`"name":"review/local"`)) {
		t.Fatalf("run: code=%d output=%s stderr=%s", code, output, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "hook.txt")); !os.IsNotExist(err) {
		t.Fatal("isolated hook escaped to source workspace")
	}
}

func TestCLIChildRunPersistsRootAndChildLogs(t *testing.T) {
	dir, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "same:\n  trigger:\n    include: child.yml\n    strategy: mirror\n",
		"child.yml":      "same:\n  script: echo child-output\n",
	})
	code, output, stderr := execute("run", "--concurrency", "1")
	if code != 0 || !strings.Contains(stderr, "child-output") {
		t.Fatalf("child run: code=%d output=%s stderr=%s", code, output, stderr)
	}
	var outcome struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal(output, &outcome); err != nil {
		t.Fatal(err)
	}
	if len(outcome.Data.Children) != 1 || outcome.Data.ID == outcome.Data.Children[0].ID {
		t.Fatalf("child identity missing: %s", output)
	}
	child := outcome.Data.Children[0]
	if len(child.Jobs) != 1 || len(child.Jobs[0].Attempts) != 1 {
		t.Fatalf("child result = %#v", child)
	}
	identity := engine.JobIdentity{RunID: child.ID, JobID: child.Jobs[0].JobID, Attempt: 1}
	for _, args := range [][]string{
		{"graph", outcome.Data.ID},
		{"log", "show", identity.AttemptID()},
		{"runs"},
	} {
		var stdout, stderr bytes.Buffer
		args = append(args, "--format", "json", "--storage-root", filepath.Join(dir, "state"))
		code := Execute(context.Background(), args, Options{
			Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
			LookupEnv: func(string) (string, bool) { return "", false },
		})
		if code != 0 {
			t.Fatalf("%v: code=%d output=%s stderr=%s", args, code, &stdout, &stderr)
		}
		if args[0] == "log" && !strings.Contains(stdout.String(), "child-output") {
			t.Fatalf("child log lost: %s", &stdout)
		}
		if args[0] == "graph" && !strings.Contains(stdout.String(), child.ID) {
			t.Fatalf("nested result not persisted: %s", &stdout)
		}
	}
}

func TestCLIChildPipelineVariableForwardingControlsExecutedEnvironment(t *testing.T) {
	for _, forward := range []bool{false, true} {
		t.Run(fmt.Sprintf("forward=%t", forward), func(t *testing.T) {
			childScript := `test "${PIPELINE_VALUE+x}" != x && echo child-isolated`
			if forward {
				childScript = `test "$PIPELINE_VALUE" = visible && echo child-forwarded`
			}
			_, execute := capabilityFixture(t, map[string]string{
				".gitlab-ci.yml": fmt.Sprintf(`stages: [build, test]
parent:
  stage: build
  script: 'test "$PIPELINE_VALUE" = visible && echo parent-visible'
child:
  stage: test
  trigger:
    include: child.yml
    strategy: mirror
    forward:
      pipeline_variables: %t
`, forward),
				"child.yml": "child:\n  script: '" + childScript + "'\n",
			})
			code, output, stderr := execute("run", "--env", "PIPELINE_VALUE=visible")
			if code != 0 || !strings.Contains(stderr, "parent-visible") || !strings.Contains(stderr, "child-") {
				t.Fatalf("forward=%t: code=%d output=%s stderr=%s", forward, code, output, stderr)
			}
		})
	}
}

func TestCLIUnavailableCapabilitiesBlockOnlyTheirJobs(t *testing.T) {
	dir, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": `build:
  script: echo build-executed
publish:
  script: echo unavailable-executed && touch must-not-run
  release: {tag_name: v1, description: first}
deploy:
  script: echo unavailable-executed && touch must-not-run
  identity: google_cloud
tagged:
  rules: [{if: $CI_COMMIT_TAG}]
  script: echo unavailable-executed && touch must-not-run
  release: {tag_name: v1, description: first}
`,
	})
	const hint = "unavailable execution capability: release; use nod run --publish"
	for _, operation := range []string{"validate", "plan", "graph"} {
		code, output, stderr := execute(operation)
		if code != 0 || !bytes.Contains(output, []byte(hint)) {
			t.Fatalf("%s: code=%d output=%s stderr=%s", operation, code, output, stderr)
		}
	}
	code, output, stderr := execute("run", "--isolation", "shared")
	if code != 1 || !bytes.Contains(output, []byte(hint)) || !bytes.Contains(output, []byte(`"outcome":"incomplete"`)) ||
		bytes.Count(output, []byte(`"status":"blocked"`)) != 2 ||
		!strings.Contains(stderr, "build-executed") || strings.Contains(stderr, "unavailable-executed") {
		t.Fatalf("unavailable capability: code=%d output=%s stderr=%s", code, output, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "must-not-run")); !os.IsNotExist(err) {
		t.Fatal("unavailable job executed")
	}
}

func TestCLIHooksRequireSourcePreparation(t *testing.T) {
	_, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "job:\n  hooks:\n    pre_get_sources_script: [echo hook-must-not-run]\n  script: echo script-must-not-run\n",
	})
	for _, flags := range [][]string{{"--isolation", "shared"}, {"--workspace-seed", "empty"}} {
		code, output, stderr := execute(append([]string{"run"}, flags...)...)
		if code != 2 || !bytes.Contains(output, []byte("source")) || strings.Contains(stderr, "must-not-run") {
			t.Fatalf("%v: code=%d output=%s stderr=%s", flags, code, output, stderr)
		}
	}
}

func TestCLIRunnerWorkflowRestrictionUsesSelectedPath(t *testing.T) {
	dir, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "workflow: {name: trusted-name}\njob:\n  tags: [shell]\n  script: echo safe\n",
		"runners.yaml":   "runners:\n  shell:\n    executor: auto\n    concurrency: 1\n    tags: [shell]\n    workflows: [trusted-name]\n",
	})
	code, output, stderr := execute("plan", "--runners", "runners.yaml")
	if code != 2 {
		t.Fatalf("untrusted display name authorized runner: code=%d output=%s stderr=%s", code, output, stderr)
	}
	identity, err := filepath.EvalSymlinks(filepath.Join(dir, ".gitlab-ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("runners:\n  shell:\n    executor: auto\n    concurrency: 1\n    tags: [shell]\n    workflows: [%q]\n", identity)
	if err := os.WriteFile(filepath.Join(dir, "runners.yaml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr = execute("plan", "--runners", "runners.yaml")
	if code != 0 || !bytes.Contains(output, []byte(`"runner":"shell"`)) {
		t.Fatalf("trusted path rejected: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestCLIUntriggeredFailureJobsDoNotSkipLaterStages(t *testing.T) {
	_, execute := capabilityFixture(t, map[string]string{".gitlab-ci.yml": `stages: [prepare, build, recover, deploy]
early: {stage: prepare, when: on_failure, script: exit 1}
build: {stage: build, script: 'test -z "$FAIL_BUILD"'}
recover: {stage: recover, when: on_failure, script: ':'}
dependent: {stage: recover, needs: [early], script: exit 1}
deploy: {stage: deploy, script: ':'}
`})
	code, output, stderr := execute("plan")
	if code != 0 || !bytes.Contains(output, []byte(`"status":"skipped"`)) ||
		!bytes.Contains(output, []byte(`"skip_reason":"when: on_failure has no earlier job that can fail"`)) {
		t.Fatalf("plan: code=%d output=%s stderr=%s", code, output, stderr)
	}
	for _, test := range []struct {
		name  string
		flags []string
		code  int
		want  map[string]engine.JobStatus
	}{
		{"success", nil, 0, map[string]engine.JobStatus{
			"early": engine.StatusSkipped, "build": engine.StatusSuccess, "recover": engine.StatusSkipped,
			"dependent": engine.StatusSkipped, "deploy": engine.StatusSuccess,
		}},
		{"failure", []string{"--env", "FAIL_BUILD=1"}, 1, map[string]engine.JobStatus{
			"early": engine.StatusSkipped, "build": engine.StatusFailed, "recover": engine.StatusSuccess,
			"dependent": engine.StatusSkipped, "deploy": engine.StatusSkipped,
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			code, output, stderr := execute(append([]string{"run"}, test.flags...)...)
			var result struct {
				Data engine.RunResult `json:"data"`
			}
			if err := json.Unmarshal(output, &result); err != nil {
				t.Fatal(err)
			}
			if code != test.code || len(result.Data.Jobs) != len(test.want) {
				t.Fatalf("run: code=%d output=%s stderr=%s", code, output, stderr)
			}
			for _, job := range result.Data.Jobs {
				if job.Status != test.want[job.JobID] {
					t.Errorf("job %s status = %s, want %s", job.JobID, job.Status, test.want[job.JobID])
				}
			}
		})
	}
}

func TestCLIReuseEvaluatesSkippedJobsAgain(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "failed-once")
	_, execute := capabilityFixture(t, map[string]string{".gitlab-ci.yml": fmt.Sprintf(`stages: [build, test, deploy, publish]
build: {stage: build, script: 'test -e "%[1]s" || { touch "%[1]s"; exit 1; }'}
test: {stage: test, script: ':'}
notify: {stage: test, when: on_failure, script: ':'}
deploy: {stage: deploy, script: ':'}
publish: {stage: publish, script: ':'}
`, marker)})
	run := func(wantCode int, want map[string]engine.JobStatus, args ...string) engine.RunResult {
		t.Helper()
		code, output, stderr := execute(append([]string{"run"}, args...)...)
		var result struct {
			Data engine.RunResult `json:"data"`
		}
		if err := json.Unmarshal(output, &result); err != nil || code != wantCode {
			t.Fatalf("run %v: code=%d err=%v output=%s stderr=%s", args, code, err, output, stderr)
		}
		for _, job := range result.Data.Jobs {
			if job.Status != want[job.JobID] {
				t.Errorf("run %v: job %s status = %s, want %s", args, job.JobID, job.Status, want[job.JobID])
			}
		}
		return result.Data
	}
	failed := run(1, map[string]engine.JobStatus{
		"build": engine.StatusFailed, "test": engine.StatusSkipped, "notify": engine.StatusSuccess, "deploy": engine.StatusSkipped, "publish": engine.StatusSkipped,
	})
	// The skipped test job must run before deploy once build succeeds.
	run(0, map[string]engine.JobStatus{
		"build": engine.StatusSuccess, "test": engine.StatusSuccess, "notify": engine.StatusReused, "deploy": engine.StatusSuccess, "publish": engine.StatusSuccess,
	}, "--reuse-from", failed.ID, "--rerun", "build", "--rerun", "deploy")
	complete := run(0, map[string]engine.JobStatus{
		"build": engine.StatusSuccess, "test": engine.StatusSuccess, "notify": engine.StatusSkipped, "deploy": engine.StatusSuccess, "publish": engine.StatusSuccess,
	})
	reused := run(0, map[string]engine.JobStatus{
		"build": engine.StatusReused, "test": engine.StatusReused, "notify": engine.StatusSkipped, "deploy": engine.StatusReused, "publish": engine.StatusSuccess,
	}, "--reuse-from", complete.ID, "--rerun", "publish")
	for _, diagnostic := range reused.Diagnostics {
		if strings.Contains(diagnostic.Message, "not recomputed") {
			t.Errorf("job skipped again made reused outputs look outdated: %s", diagnostic.Message)
		}
	}
}

func TestCLIAttemptVariablesDoNotPreventRetry(t *testing.T) {
	_, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "job:\n  script: ['echo \"attempt=$CI_JOB_ID=$CI_JOB_STARTED_AT\"', exit 1]\n",
	})
	pattern := regexp.MustCompile(`(?m)^attempt=([1-9][0-9]*)=[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`)
	var ids []string
	for _, args := range [][]string{{"run"}, {"run", "--retry"}} {
		code, output, stderr := execute(args...)
		match := pattern.FindStringSubmatch(stderr)
		if code != 1 || match == nil || !bytes.Contains(output, []byte(`"status":"failed"`)) {
			t.Fatalf("%v: code=%d output=%s stderr=%s", args, code, output, stderr)
		}
		ids = append(ids, match[1])
	}
	if ids[0] == ids[1] {
		t.Fatalf("runs shared CI_JOB_ID %s", ids[0])
	}
}
