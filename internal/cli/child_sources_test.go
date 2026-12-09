package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/cli/logs"
	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
)

func runChildFixture(t *testing.T, dir string, extra ...string) (int, engine.RunResult, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	args := []string{"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json",
		"--runners=", "--storage-root", filepath.Join(dir, "store")}
	args = append(args, extra...)
	code := Execute(context.Background(), args, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(name string) (string, bool) {
			switch name {
			case "PATH":
				return os.Getenv("PATH"), true
			case "XDG_STATE_HOME":
				return filepath.Join(dir, "state"), true
			}
			return "", false
		},
	})
	var response struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatalf("decode result: %v output=%s stderr=%s", err, stdout.String(), stderr.String())
	}
	return code, response.Data, stdout.String() + stderr.String()
}

func TestGitLabDynamicChildRunsFromPublishedArtifact(t *testing.T) {
	dir := t.TempDir()
	source := `generate:
  script:
    - |
      printf '%s\n' 'child:' '  needs:' '    - pipeline: $PARENT' '      job: generate' '  script: cat marker' > child.yml
    - echo artifact-child-success > marker
  artifacts:
    paths: [child.yml, marker]
bridge:
  needs: [generate]
  variables:
    PARENT: $CI_PIPELINE_ID
  trigger:
    include:
      - artifact: child.yml
        job: generate
    strategy: mirror
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, result, output := runChildFixture(t, dir)
	if code != 0 || result.Outcome != engine.OutcomeSuccess || len(result.Children) != 1 ||
		!strings.Contains(output, "artifact-child-success") {
		t.Fatalf("dynamic child code=%d result=%#v output=%s", code, result, output)
	}
	store, err := storelocal.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	record, err := store.Lookup("runs", result.ID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	if err := store.Read(record, &data); err != nil {
		t.Fatal(err)
	}
	var snapshot engine.RunSnapshot
	if err := json.Unmarshal(data.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, job := range snapshot.Plan.Jobs {
		if job.ID == "bridge" && (job.Deferred || job.Child == nil || len(job.Child.Jobs) != 1 ||
			len(job.Child.Jobs[0].Upstream) != 1) {
			t.Fatalf("resolved child graph was not retained: %#v", job)
		}
	}
}

func TestGitLabDynamicChildUsesAutomaticRunnerFallback(t *testing.T) {
	dir := t.TempDir()
	source := `generate:
  script:
    - "printf '%s\n' 'child:' '  tags: [new-runner]' '  script: echo child-fallback' > child.yml"
  artifacts:
    paths: [child.yml]
bridge:
  needs: [generate]
  trigger:
    include:
      - artifact: child.yml
        job: generate
    strategy: mirror
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, result, output := runChildFixture(t, dir)
	if code != 0 || result.Outcome != engine.OutcomeSuccess || len(result.Children) != 1 ||
		!strings.Contains(output, "child-fallback") || !strings.Contains(output, "plan.runner.fallback") {
		t.Fatalf("dynamic child fallback code=%d result=%#v output=%s", code, result, output)
	}
	code, graph, stderr := logInvocation(t, dir, "graph", result.ID, "--storage-root", filepath.Join(dir, "store"), "--format=json")
	if code != 0 || stderr != "" || !strings.Contains(graph, `"runner_fallback":true`) ||
		!strings.Contains(graph, `"code":"plan.runner.fallback"`) {
		t.Fatalf("stored dynamic child graph: code=%d output=%s stderr=%s", code, graph, stderr)
	}
	attempt := result.Children[0].Jobs[0].Attempts[0].ID
	code, inspect, stderr := logInvocation(t, dir, "inspect", attempt, "--storage-root", filepath.Join(dir, "store"))
	if code != 0 || !strings.Contains(inspect, "Runner fallback: automatic") {
		t.Fatalf("stored dynamic child inspect: code=%d output=%s stderr=%s", code, inspect, stderr)
	}
	code, inspect, stderr = logInvocation(t, dir, "inspect", attempt, "--storage-root", filepath.Join(dir, "store"), "--format=json")
	if code != 0 || stderr != "" || !strings.Contains(inspect, `"runner_fallback":true`) {
		t.Fatalf("stored dynamic child JSON inspect: code=%d output=%s stderr=%s", code, inspect, stderr)
	}
}

func TestGitLabProjectTriggerHonorsNoGitContextAndRootInputs(t *testing.T) {
	project, git, write := mrRepository(t)
	git("checkout", "--quiet", "-b", "release")
	write(".gitlab-ci.yml", `build:
  inputs:
    mode: {default: child}
  script:
    - test '${{ job.inputs.mode }}' = child
    - test -z "$CI_COMMIT_BRANCH"
    - test -z "$CI_COMMIT_SHA"
    - test -z "$CI_COMMIT_REF_NAME"
`)
	dir := t.TempDir()
	parentSource := `build:
  inputs:
    mode: {default: root}
  script: test '${{ job.inputs.mode }}' = override
bridge:
  needs: [build]
  trigger:
    project: team/other
    branch: release
    strategy: mirror
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(parentSource), 0600); err != nil {
		t.Fatal(err)
	}
	code, result, output := runChildFixture(t, dir, "--project-workspace", "team/other="+project,
		"--no-git-context", "--job-input", "build/mode=override")
	if code != 0 || result.Outcome != engine.OutcomeSuccess || len(result.Children) != 1 {
		t.Fatalf("project context/input scoping: code=%d result=%#v output=%s", code, result, output)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"),
		[]byte(strings.Replace(parentSource, "branch: release", "branch: main", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	code, _, output = runChildFixture(t, dir, "--project-workspace", "team/other="+project, "--no-git-context")
	if code != 2 || !strings.Contains(output, `does not match project`) {
		t.Fatalf("checkout verification was disabled with context: code=%d output=%s", code, output)
	}
}

func TestGitLabProjectTriggerUsesOnlyTrustedCheckout(t *testing.T) {
	dir, project := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(`bridge:
  trigger:
    project: team/other
    inputs:
      message: mapped-project-success
    strategy: mirror
`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".gitlab-ci.yml"), []byte(`spec:
  inputs:
    message:
      type: string
---
child:
  script:
    - test -f other-only
    - echo '$[[ inputs.message ]]'
  artifacts:
    paths: [other-only]
`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "other-only"), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	code, _, output := runChildFixture(t, dir)
	if code != 2 || !strings.Contains(output, "explicitly trusted project workspace") {
		t.Fatalf("untrusted project accepted: code=%d output=%s", code, output)
	}
	code, result, output := runChildFixture(t, dir, "--project-workspace", "team/other="+project)
	if code != 0 || result.Outcome != engine.OutcomeSuccess || len(result.Children) != 1 ||
		!strings.Contains(output, "mapped-project-success") {
		t.Fatalf("project child code=%d result=%#v output=%s", code, result, output)
	}
	store, err := storelocal.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	child := result.Children[0]
	attempt := child.Jobs[0].Attempts[0]
	record, err := store.Lookup("logs", attempt.ID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var metadata logs.Metadata
	if err := json.Unmarshal(record.Metadata, &metadata); err != nil {
		t.Fatal(err)
	}
	scope := storeScope(settings.Settings{Workspace: project})
	if metadata.ArtifactScope != scope {
		t.Fatalf("project log uses parent artifact scope: %#v", metadata)
	}
	if _, err := artifact.Load(context.Background(), store, scope, artifact.Identity{RunID: child.ID, JobID: "child", Attempt: 1}); err != nil {
		t.Fatalf("project artifacts not readable in their own scope: %v", err)
	}
}

func TestGitLabDynamicChildFailsOnMissingOrInvalidPublishedConfiguration(t *testing.T) {
	for _, test := range []struct {
		name, script, message string
	}{
		{"missing", "true", "must succeed and publish artifacts"},
		{"invalid", "echo 'invalid: scalar' > child.yml", "invalid child workflow"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			source := "generate:\n  script: |\n    " + test.script + `
  artifacts:
    paths: [child.yml]
bridge:
  needs: [generate]
  trigger:
    include:
      - artifact: child.yml
        job: generate
    strategy: mirror
`
			if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
			code, result, output := runChildFixture(t, dir)
			if code != 1 || result.Outcome != engine.OutcomeFailed || len(result.Children) != 0 ||
				!strings.Contains(output, test.message) {
				t.Fatalf("code=%d result=%#v output=%s", code, result, output)
			}
		})
	}
}
