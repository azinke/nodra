//go:build linux

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/backend/oci"
	"github.com/azinke/nodra/pkg/engine"
)

const ociTestJobImage = "docker.io/library/alpine:3.20"
const ociTestServiceImage = "docker.io/library/busybox:1.36.1"

func requiredOCIRuntime(t *testing.T) string {
	t.Helper()
	name := os.Getenv("NODRA_TEST_OCI_RUNTIME")
	if name == "" {
		t.Skip("set NODRA_TEST_OCI_RUNTIME to enable Linux OCI integration")
	}
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, path, "info").CombinedOutput(); err != nil {
		t.Fatalf("OCI runtime %q unavailable: %v\n%s", path, err, output)
	}
	return path
}

func writeOCITestRunners(t *testing.T, dir, runtimePath string) {
	t.Helper()
	runner := fmt.Sprintf("runners:\n  test:\n    executor: oci\n    tags: [oci]\n    concurrency: 1\n    oci: {runtime: %q}\n", runtimePath)
	if err := os.WriteFile(filepath.Join(dir, "runners.yaml"), []byte(runner), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestOCIWorkflowRuntime(t *testing.T) {
	runtimePath := requiredOCIRuntime(t)
	root, err := os.MkdirTemp("", "nod-oci-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("git", "init", "--quiet", project).CombinedOutput(); err != nil {
		t.Fatalf("initialize project repository: %v\n%s", err, output)
	}
	gitInfo := filepath.Join(project, ".git", "info")
	if err := os.WriteFile(filepath.Join(gitInfo, "exclude"), []byte("original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	writeOCITestRunners(t, project, runtimePath)
	workflow := fmt.Sprintf(`default:
  image: %s
  tags: [oci]

offline:
  services: &web
    - name: %s
      alias: web
      entrypoint: ["/bin/sh", "-c"]
      command: ["mkdir -p /www; echo healthy > /www/index.html; exec httpd -f -p 8080 -h /www"]
  script:
    - 'for i in $(seq 1 30); do wget -T 1 -q -O report.txt http://web:8080/ && break; sleep 1; done'
    - grep -qx healthy report.txt
  artifacts:
    paths: [report.txt]

fast_failure:
  services:
    - name: %s
      alias: broken
      entrypoint: ["/bin/sh", "-c"]
      command: ["echo OCI_STARTUP_FAILURE >&2; exit 19"]
  script: exit 17
  after_script: echo "OCI_AFTER_SCRIPT_$CI_JOB_STATUS"

cancel:
  services: *web
  script: 'touch cancel-ready; exec sleep 90'

nonroot_workspace:
  image:
    name: %s
    docker:
      user: "12345:12345"
  script:
    - 'test "$CI_PROJECT_DIR" = /workspace'
    - 'test -d "$CI_PROJECT_DIR"'
    - 'mkdir -p "$CI_PROJECT_DIR/output"'
    - 'echo writable > "$CI_PROJECT_DIR/output/result"'
    - 'test "$(cat "$CI_PROJECT_DIR/output/result")" = writable'
    - 'echo ignored >> "$CI_PROJECT_DIR/.git/info/exclude"'
    - 'grep -qx ignored "$CI_PROJECT_DIR/.git/info/exclude"'
`, ociTestJobImage, ociTestServiceImage, ociTestServiceImage, ociTestJobImage)
	if err := os.WriteFile(filepath.Join(project, ".gitlab-ci.yml"), []byte(workflow), 0600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "state")
	call := func(ctx context.Context, args ...string) (int, string, string) {
		var out, stderr bytes.Buffer
		options := Options{Dir: project, UserConfig: filepath.Join(root, "user.yaml"), Stdout: &out, Stderr: &stderr}
		args = append(args, "--storage-root", state)
		code := Execute(ctx, args, options)
		return code, out.String(), stderr.String()
	}
	workflowArgs := []string{"--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--runners", "runners.yaml", "--no-git-context", "--format", "json"}
	work := func(ctx context.Context, operation, job string, more ...string) (int, string, string) {
		args := append([]string{operation, job}, workflowArgs...)
		return call(ctx, append(args, more...)...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	code, out, stderr := work(ctx, "pull", "offline")
	var pulled struct{ Data []oci.ImagePull }
	if err := json.Unmarshal([]byte(out), &pulled); code != 0 || err != nil ||
		!slices.ContainsFunc(pulled.Data, func(pull oci.ImagePull) bool { return pull.Image == ociTestJobImage }) ||
		!slices.ContainsFunc(pulled.Data, func(pull oci.ImagePull) bool { return pull.Image == ociTestServiceImage }) {
		t.Fatalf("prefetch returned %d: %v\n%s\n%s", code, err, out, stderr)
	}

	run := func(t *testing.T, job string, exit int) engine.RunResult {
		t.Helper()
		code, out, stderr := work(ctx, "run", job, "--offline")
		result := decodeOCITestRun(t, code, exit, out, stderr)
		assertOCIResourcesGone(t, ctx, runtimePath, result.ID)
		return result
	}
	t.Run("offline and artifacts", func(t *testing.T) {
		result := run(t, "offline", 0)
		if result.Outcome != engine.OutcomeSuccess || !result.Jobs[0].ArtifactsPublished {
			t.Fatalf("offline result: %#v", result)
		}
		destination := filepath.Join(root, "extracted")
		code, out, stderr := call(ctx, "artifact", "extract", result.Jobs[0].Attempts[0].ID, "--output", destination)
		report, err := os.ReadFile(filepath.Join(destination, "report.txt"))
		if code != 0 || err != nil || string(report) != "healthy\n" {
			t.Fatalf("extract returned %d: %v %q\n%s\n%s", code, err, report, out, stderr)
		}
	})
	t.Run("non-root workspace", func(t *testing.T) {
		result := run(t, "nonroot_workspace", 0)
		if result.Outcome != engine.OutcomeSuccess {
			t.Fatalf("non-root workspace result: %#v", result)
		}
		data, err := os.ReadFile(filepath.Join(gitInfo, "exclude"))
		if err != nil || string(data) != "original\n" {
			t.Fatalf("source Git exclude changed: %q, %v", data, err)
		}
	})
	t.Run("fast service failure", func(t *testing.T) {
		result := run(t, "fast_failure", 1)
		attempt := result.Jobs[0].Attempts[0]
		if attempt.ExitCode != 17 {
			t.Fatalf("unexpected script result: %#v", attempt)
		}
		code, out, stderr := call(ctx, "log", "show", attempt.ID)
		if code != 0 || !strings.Contains(out, "OCI_STARTUP_FAILURE") || !strings.Contains(out, `"broken"`) ||
			!strings.Contains(out, "OCI_AFTER_SCRIPT_failed") {
			t.Fatalf("retained service log returned %d:\n%s\n%s", code, out, stderr)
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		runCtx, stop := context.WithCancel(ctx)
		defer stop()
		type processResult struct {
			code        int
			out, stderr string
		}
		done := make(chan processResult, 1)
		go func() {
			code, out, stderr := work(runCtx, "run", "cancel", "--offline", "--isolation", "shared")
			done <- processResult{code, out, stderr}
		}()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		startup := time.NewTimer(30 * time.Second)
		defer startup.Stop()
		for {
			if _, err := os.Stat(filepath.Join(project, "cancel-ready")); err == nil {
				break
			}
			select {
			case result := <-done:
				t.Fatalf("job ended before cancellation: %d\n%s\n%s", result.code, result.out, result.stderr)
			case <-startup.C:
				stop()
				result := <-done
				t.Fatalf("job did not start: %d\n%s\n%s", result.code, result.out, result.stderr)
			case <-ticker.C:
			}
		}
		stop()
		process := <-done
		result := decodeOCITestRun(t, process.code, 130, process.out, process.stderr)
		if result.Outcome != engine.OutcomeCanceled {
			t.Fatalf("unexpected cancellation result: %#v", result)
		}
		assertOCIResourcesGone(t, ctx, runtimePath, result.ID)
	})
}

func decodeOCITestRun(t *testing.T, code, want int, out, stderr string) engine.RunResult {
	t.Helper()
	var body struct{ Data engine.RunResult }
	if err := json.Unmarshal([]byte(out), &body); err != nil || code != want ||
		body.Data.ID == "" || len(body.Data.Jobs) != 1 || len(body.Data.Jobs[0].Attempts) != 1 {
		t.Fatalf("run returned %d (want %d): %v\n%s\n%s", code, want, err, out, stderr)
	}
	return body.Data
}

func assertOCIResourcesGone(t *testing.T, ctx context.Context, runtimePath, runID string) {
	t.Helper()
	filter := "label=nod.run=" + runID
	for _, args := range [][]string{{"ps", "--all"}, {"network", "ls"}} {
		output, err := exec.CommandContext(ctx, runtimePath, append(args, "--quiet", "--filter", filter)...).CombinedOutput()
		if err != nil || strings.TrimSpace(string(output)) != "" {
			t.Errorf("OCI %s cleanup: %v\n%s", strings.Join(args, " "), err, output)
		}
	}
}
