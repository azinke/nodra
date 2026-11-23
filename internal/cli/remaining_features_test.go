package cli

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/publish"
)

func TestCLISimulationUsesSchedulerAndPublishesPlaceholders(t *testing.T) {
	dir, state := t.TempDir(), t.TempDir()
	source := `build:
  stage: build
  script: touch should-not-exist
  artifacts:
    paths: [out, out/*.txt]
    reports:
      dotenv: out/result.env
test:
  stage: test
  needs: [build]
  script: exit 19
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := configInvocation(t, dir, filepath.Join(state, "user.yaml"), nil,
		"run", "--simulate", "--detach=false", "--shell-on-failure=false", "--record-project-artifacts=false",
		"--watch-content=false", "--storage-root", state, "--format", "jsonl")
	if code != 0 || !strings.Contains(output, `"simulated":true`) || !strings.Contains(output, `"artifacts_published":true`) ||
		!strings.Contains(output, `"type":"job_started"`) || !strings.Contains(output, `"type":"result"`) {
		t.Fatalf("simulation exit=%d stdout=%s stderr=%s", code, output, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "should-not-exist")); !os.IsNotExist(err) {
		t.Fatalf("simulation mutated the checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "simulation")); err != nil {
		t.Fatalf("simulation did not use a separate store: %v", err)
	}
}

func TestCLIPublishUsesPrivateLocalReleaseAndPackages(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("requires curl")
	}
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX job shell")
	}
	dir, state := t.TempDir(), t.TempDir()
	source := `release:
  script:
    - printf 'package contents' > app.bin
    - ': > notes.md'
    - 'curl --disable --silent --show-error --fail --header "JOB-TOKEN: $CI_JOB_TOKEN" --upload-file app.bin "$CI_API_V4_URL/projects/$CI_PROJECT_ID/packages/generic/app/v1/app.bin"'
  release:
    tag_name: v1
    description: ./notes.md
  after_script:
    - 'curl --disable --silent --show-error --fail --header "JOB-TOKEN: $CI_JOB_TOKEN" "$CI_API_V4_URL/projects/$CI_PROJECT_ID/releases/v1" > after.json'
  artifacts:
    paths: [after.json]
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"run", "--publish", "--storage-root", state, "--format", "json"}
	code, output, stderr := configInvocation(t, dir, filepath.Join(state, "user.yaml"), nil, args...)
	if code != 0 || !strings.Contains(output, `"outcome":"success"`) {
		t.Fatalf("publish exit=%d stdout=%s stderr=%s", code, output, stderr)
	}
	scope := storeScope(settings.Settings{Workspace: dir})
	store, err := publish.Open(filepath.Join(state, "publications", strings.TrimPrefix(scope, "workspace:")))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	record, err := store.Get("release:local", "v1")
	if err != nil {
		t.Fatal(err)
	}
	var release map[string]string
	err = json.NewDecoder(record).Decode(&release)
	record.Close()
	if err != nil || release["description"] != "" || release["name"] != "v1" {
		t.Fatalf("release=%v err=%v", release, err)
	}
	savedPackage, err := store.Get("package:local", strings.Join([]string{"app", "v1", "app.bin"}, "\x00"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(savedPackage)
	savedPackage.Close()
	if err != nil || string(data) != "package contents" {
		t.Fatalf("package %q err=%v", data, err)
	}
}

func TestCLIPrivateVariablesFollowScopeAndStayOutOfOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires shell and file variables")
	}
	dir, state := t.TempDir(), t.TempDir()
	source := `variables:
  MODE: yaml
deploy:
  environment:
    name: staging/blue
  script:
    - test "$MODE" = pipeline
    - test -f "$CREDENTIAL"
    - cat "$CREDENTIAL"
    - test "$GROUP" = matched
    - test -z "${PROTECTED_VALUE:-}"
`
	variables := `variables:
- name: MODE
  value: source
- name: CREDENTIAL
  scope: staging/*
  value: private-test-file-value
  file: true
- name: GROUP
  value: fallback
- name: GROUP
  scope: staging/blue
  value: matched
- name: PROTECTED_VALUE
  protected: true
  value: forbidden
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(state, "vars.yaml")
	if err := os.WriteFile(file, []byte(variables), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := configInvocation(t, dir, filepath.Join(state, "user.yaml"), nil,
		"run", "--vars", file, "--env", "MODE=pipeline", "--storage-root", state, "--format", "json")
	if code != 0 || !strings.Contains(output, `"outcome":"success"`) ||
		strings.Contains(output+stderr, "private-test-file-value") || !strings.Contains(stderr, "[REDACTED]") {
		t.Fatalf("variable run exit=%d stdout=%s stderr=%s", code, output, stderr)
	}
}

func TestCLIMergedPrintsResolvedSource(t *testing.T) {
	dir, state := t.TempDir(), t.TempDir()
	for name, source := range map[string]string{
		".gitlab-ci.yml": "include: child.yml\njob:\n  extends: .base\n",
		"child.yml":      ".base:\n  script: echo ready\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	code, output, stderr := configInvocation(t, dir, filepath.Join(state, "user.yaml"), nil, "plan", "--merged")
	if code != 0 || !strings.Contains(output, "script: echo ready") || strings.Contains(output, "include:") {
		t.Fatalf("merged exit=%d stdout=%s stderr=%s", code, output, stderr)
	}
	for _, flag := range []string{"stage", "job-pattern", "job-regex", "exclude", "from", "until"} {
		code, output, stderr := configInvocation(t, dir, filepath.Join(state, "user.yaml"), nil,
			"plan", "--merged", "--"+flag+"=job", "--format=json")
		if code != 2 || !strings.Contains(output, "cannot be combined with job selection") {
			t.Errorf("merged with --%s exit=%d stdout=%s stderr=%s", flag, code, output, stderr)
		}
	}
}
