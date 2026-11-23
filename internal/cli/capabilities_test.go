package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

func TestCLIUnavailableCapabilitiesWarnWithoutExecuting(t *testing.T) {
	dir, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "job:\n  script: echo unavailable-executed && touch must-not-run\n  identity: google_cloud\n",
	})
	code, output, stderr := execute("run")
	if code == 0 || !bytes.Contains(output, []byte("gitlab.keyword.unavailable")) || strings.Contains(stderr, "unavailable-executed") {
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
