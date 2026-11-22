package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func selectionRun(t *testing.T, dir, state string, args ...string) (int, engine.RunResult, string) {
	t.Helper()
	code, output, _ := retryInvocation(t, dir, state, append(args, "--format", "json")...)
	doc := document(t, output, code)
	var result engine.RunResult
	if data, ok := doc["data"]; ok {
		encoded, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(encoded, &result); err != nil {
			t.Fatal(err)
		}
	}
	return code, result, output
}

func TestReuseNamedFullRunForFocusedJobPreservesArtifacts(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	path := filepath.Join(dir, "nod.workflow.json")
	source := fmt.Sprintf(`{"version":1,"jobs":[
		{"id":"build","command":%s,"artifacts":{"paths":["out/"]}},
		{"id":"test","command":%s,"dependencies":[{"job":"build"}],"artifacts":{"producers":["build"]}},
		{"id":"unrelated","command":%s}
	]}`, testCommand(t, "artifacts"), testCommand(t, "verify-artifacts-failure"), testCommand(t, "success"))
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, first, output := selectionRun(t, dir, state, "run", "--file", path)
	if code != 1 {
		t.Fatalf("initial run code=%d: %s", code, output)
	}
	code, focused, output := selectionRun(t, dir, state, "run", "test", "--file", path, "--no-deps", "--reuse-from", first.ID)
	if code != 1 || len(focused.Jobs) != 2 {
		t.Fatalf("focused run code=%d: %s", code, output)
	}
	if focused.Jobs[0].Status != engine.StatusReused || focused.Jobs[0].ArtifactRunID != first.ID || focused.Jobs[1].Attempts[0].ExitCode != 7 {
		t.Fatalf("artifact reuse did not preserve source: %#v", focused)
	}
	code, retried, output := selectionRun(t, dir, state, "run", "test", "--file", path, "--retry-from", focused.ID)
	if code != 1 || len(retried.Jobs) != 2 || retried.Jobs[0].ArtifactRunID != first.ID || retried.Jobs[1].Attempts[0].ExitCode != 7 {
		t.Fatalf("focused retry lost its own selection fingerprint code=%d: %s", code, output)
	}
	if err := os.WriteFile(filepath.Join(dir, "source.txt"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	code, _, output = selectionRun(t, dir, state, "run", "test", "--file", path, "--no-deps", "--reuse-from", first.ID)
	if code != 2 || !strings.Contains(output, "execution context changed") {
		t.Fatalf("changed source accepted code=%d: %s", code, output)
	}
}

func TestReuseSuccessfulRunRerunsOnlyRequestedJob(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	path := filepath.Join(dir, "nod.workflow.json")
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"build","command":%s},{"id":"test","command":%s,"dependencies":[{"job":"build"}]}]}`, testCommand(t, "success"), testCommand(t, "success"))
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, first, output := selectionRun(t, dir, state, "run", "--file", path)
	if code != 0 {
		t.Fatalf("initial success code=%d: %s", code, output)
	}
	code, second, output := selectionRun(t, dir, state, "run", "--file", path, "--reuse-from", first.ID, "--rerun", "test")
	if code != 0 || second.Jobs[0].Status != engine.StatusReused || second.Jobs[1].Status != engine.StatusSuccess || len(second.Jobs[1].Attempts) != 1 {
		t.Fatalf("successful source reuse code=%d: %s", code, output)
	}
}

func TestRetryChildPipelineReusesSuccessfulChildJob(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("requires sh")
	}
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	files := map[string]string{
		".gitlab-ci.yml": "bridge:\n  trigger:\n    include: child.yml\n    strategy: mirror\n",
		"child.yml":      "build:\n  stage: build\n  script: echo built\ntest:\n  stage: test\n  needs: [build]\n  script: exit 1\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--no-git-context"}
	code, first, output := selectionRun(t, dir, state, args...)
	if code != 1 || len(first.Children) != 1 {
		t.Fatalf("first child code=%d: %s", code, output)
	}
	code, second, output := selectionRun(t, dir, state, append(args, "--retry-from", first.ID)...)
	if code != 1 || len(second.Children) != 1 {
		t.Fatalf("retry child code=%d: %s", code, output)
	}
	child := second.Children[0]
	if child.ID == first.Children[0].ID || child.ParentRunID != second.ID || child.Jobs[0].Status != engine.StatusReused || child.Jobs[1].Status != engine.StatusFailed {
		t.Fatalf("child retry identity/reuse: %#v", second)
	}
}

func TestRetryManualChildRequiresExplicitChildApproval(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("requires sh")
	}
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	files := map[string]string{
		".gitlab-ci.yml": "bridge:\n  trigger:\n    include: child.yml\n    strategy: mirror\n",
		"child.yml":      "build:\n  stage: build\n  script: ':'\npublish:\n  stage: test\n  needs: [build]\n  script: ':'\n  when: manual\n  allow_failure: false\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--no-git-context"}
	code, first, output := selectionRun(t, dir, state, args...)
	if code != 1 || len(first.Children) != 1 || first.Children[0].Jobs[1].Status != engine.StatusManual {
		t.Fatalf("manual child code=%d: %s", code, output)
	}
	code, second, output := selectionRun(t, dir, state, append(args, "--retry-from", first.ID, "--approve", "bridge/publish")...)
	if code != 0 || len(second.Children) != 1 || second.Children[0].Jobs[0].Status != engine.StatusReused || second.Children[0].Jobs[1].Status != engine.StatusSuccess {
		t.Fatalf("manual child retry code=%d: %s", code, output)
	}
}

func TestRetryTriggerWithAutomaticChildAttemptsUsesLatestChild(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	path := filepath.Join(dir, "nod.workflow.json")
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"bridge","retries":1,"trigger":{"strategy":"mirror","workflow":{"version":1,"jobs":[
		{"id":"build","command":%s},
		{"id":"test","command":%s,"dependencies":[{"job":"build"}]}
	]}}}]}`, testCommand(t, "success"), testCommand(t, "failure"))
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, first, output := selectionRun(t, dir, state, "run", "--file", path)
	if code != 1 || len(first.Children) != 2 {
		t.Fatalf("automatic child attempts code=%d: %s", code, output)
	}
	code, second, output := selectionRun(t, dir, state, "run", "--file", path, "--retry-from", first.ID)
	if code != 1 || len(second.Children) != 2 {
		t.Fatalf("automatic child retry code=%d: %s", code, output)
	}
	for _, child := range second.Children {
		if child.Jobs[0].Status != engine.StatusReused || child.Jobs[0].ReusedFrom != first.Children[1].ID {
			t.Fatalf("retry selected wrong historical child: %#v", second)
		}
	}
}

func TestRetryApprovesOptionalManualChildUnderSuccessfulTrigger(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("requires sh")
	}
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	for name, content := range map[string]string{
		".gitlab-ci.yml": "bridge:\n  trigger:\n    include: child.yml\n    strategy: mirror\n",
		"child.yml":      "build:\n  stage: build\n  script: ':'\npublish:\n  stage: test\n  needs: [build]\n  script: ':'\n  when: manual\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--no-git-context"}
	code, first, output := selectionRun(t, dir, state, args...)
	if code != 0 || len(first.Children) != 1 || first.Children[0].Jobs[1].Status != engine.StatusManual {
		t.Fatalf("initial optional manual child code=%d: %s", code, output)
	}
	code, _, output = selectionRun(t, dir, state, append(args, "--retry-from", first.ID)...)
	if code != 2 || !strings.Contains(output, "no failed or manual jobs") {
		t.Fatalf("unapproved successful source retried code=%d: %s", code, output)
	}
	code, second, output := selectionRun(t, dir, state, append(args, "--retry-from", first.ID, "--approve", "bridge/publish")...)
	if code != 0 || len(second.Children) != 1 || second.Children[0].Jobs[0].Status != engine.StatusReused || second.Children[0].Jobs[1].Status != engine.StatusSuccess {
		t.Fatalf("approved optional child code=%d: %s", code, output)
	}
}
