package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestEnvironmentStopWorksWithJSON(t *testing.T) {
	dir, state := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "nod.workflow.json")
	config := fmt.Sprintf(`{"version":1,"jobs":[
		{"id":"deploy","command":%s,"environment":{"name":"preview","deployment_tier":"preview","on_stop":"cleanup"}},
		{"id":"cleanup","command":%s,"manual":true,"allow_failure":true,"environment":{"name":"preview","action":"stop"}}
	]}`, testCommand(t, "success"), testCommand(t, "success"))
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	code, source, output := selectionRun(t, dir, state, "run", "--file", path)
	if code != 0 || source.ID == "" {
		t.Fatalf("deployment exit=%d: %s", code, output)
	}
	code, stopped, output := selectionRun(t, dir, state, "env", "stop", "preview", source.ID, "--file", path)
	if code != 0 {
		t.Fatalf("cleanup exit=%d: %s", code, output)
	}
	assertStopJobs(t, stopped, map[string]engine.JobStatus{"deploy": engine.StatusReused, "cleanup": engine.StatusSuccess})
}

func TestEnvironmentStopReusesDeploymentAndSuccessfulCleanup(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("requires sh")
	}
	dir, state := t.TempDir(), t.TempDir()
	ready := filepath.Join(t.TempDir(), "ready")
	path := filepath.Join(dir, ".gitlab-ci.yml")
	config := `
deploy-a:
  script: echo deployed > bundle.txt
  artifacts: {paths: [bundle.txt]}
  environment: {name: review/example, on_stop: stop-a}
deploy-b:
  script: ':'
  environment: {name: review/example, on_stop: stop-b}
optional-check:
  script: exit 8
  when: manual
stop-a:
  needs: [deploy-a, optional-check]
  script: test -s bundle.txt
  when: manual
  environment: {name: review/example, action: stop}
stop-b:
  script: test -f "$STOP_READY"
  when: manual
  environment: {name: review/example, action: stop}
unrelated:
  script: exit 7
  identity: google_cloud
`
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	invoke := func(command ...string) (int, engine.RunResult, string) {
		return selectionRun(t, dir, state, append(command, "--frontend", "gitlab", "--file", path, "--env", "STOP_READY="+ready)...)
	}
	code, invalid, output := invoke("env", "stop", "", "")
	if code != 2 || invalid.ID != "" || !strings.Contains(output, "requires a name and retained run ID") {
		t.Fatalf("empty stop arguments exit=%d: %s", code, output)
	}
	code, deployed, output := invoke("run", "deploy-a", "deploy-b", "stop-a", "stop-b")
	if code != 0 {
		t.Fatalf("deployment exit=%d: %s", code, output)
	}
	code, first, output := invoke("env", "stop", "review/example", deployed.ID[:12])
	if code != 1 {
		t.Fatalf("failed teardown exit=%d: %s", code, output)
	}
	assertStopJobs(t, first, map[string]engine.JobStatus{
		"deploy-a": engine.StatusReused, "deploy-b": engine.StatusReused,
		"optional-check": engine.StatusManual,
		"stop-a":         engine.StatusSuccess, "stop-b": engine.StatusFailed,
	})
	if err := os.WriteFile(ready, nil, 0600); err != nil {
		t.Fatal(err)
	}
	code, second, output := invoke("env", "stop", "review/example", first.ID)
	if code != 0 {
		t.Fatalf("teardown retry exit=%d: %s", code, output)
	}
	assertStopJobs(t, second, map[string]engine.JobStatus{
		"deploy-a": engine.StatusReused, "deploy-b": engine.StatusReused,
		"optional-check": engine.StatusManual,
		"stop-a":         engine.StatusReused, "stop-b": engine.StatusSuccess,
	})
	code, _, output = invoke("env", "stop", "review/example", second.ID)
	if code != 2 || !strings.Contains(output, "no pending stop jobs") {
		t.Fatalf("completed teardown was accepted exit=%d: %s", code, output)
	}
}

func assertStopJobs(t *testing.T, result engine.RunResult, want map[string]engine.JobStatus) {
	t.Helper()
	if len(result.Jobs) != len(want) {
		t.Fatalf("expected %d jobs, got %#v", len(want), result.Jobs)
	}
	for _, job := range result.Jobs {
		if job.Status != want[job.JobID] {
			t.Errorf("job %s status = %s, want %s", job.JobID, job.Status, want[job.JobID])
		}
	}
}
