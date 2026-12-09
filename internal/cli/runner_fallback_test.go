package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestCLITaggedGitLabJobsFallBackToAutomaticBackend(t *testing.T) {
	source := `shell-job:
  tags: [shell]
  script:
    - '[[ -n "${BASH_VERSION:-}" ]]'
    - 'test "$CI_JOB_NAME" = "shell-job"'
    - 'printf "auto-shell-executed\n"'
  after_script:
    - 'test "$CI_JOB_STATUS" = "success"'
    - 'printf "auto-after-script\n"'
`
	for _, test := range []struct {
		name  string
		flags []string
	}{
		{name: "no runner configuration"},
		{name: "explicitly empty runner configuration", flags: []string{"--runners="}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir, execute := capabilityFixture(t, map[string]string{".gitlab-ci.yml": source})
			code, plan, stderr := execute(append([]string{"plan"}, test.flags...)...)
			if code != 0 || stderr != "" || strings.Contains(string(plan), `"status":"blocked"`) ||
				!hasRunnerFallbackDiagnostic(t, plan) {
				t.Fatalf("plan: code=%d output=%s stderr=%s", code, plan, stderr)
			}

			code, output, stderr := execute(append([]string{"run"}, test.flags...)...)
			if code != 0 || strings.Contains(string(output), `"status":"blocked"`) ||
				!hasRunnerFallbackDiagnostic(t, output) ||
				!strings.Contains(stderr, "auto-shell-executed") ||
				!strings.Contains(stderr, "auto-after-script") {
				t.Fatalf("run: code=%d output=%s stderr=%s", code, output, stderr)
			}
			var result struct {
				Data        engine.RunResult      `json:"data"`
				Diagnostics []workflow.Diagnostic `json:"diagnostics"`
			}
			if err := json.Unmarshal(output, &result); err != nil {
				t.Fatal(err)
			}
			if result.Data.Outcome != engine.OutcomeSuccess || len(result.Data.Jobs) != 1 ||
				result.Data.Jobs[0].Status != engine.StatusSuccess {
				t.Fatalf("automatic run result = %#v", result.Data)
			}
			code, graph, stderr := logInvocation(t, dir, "graph", result.Data.ID, "--format=json")
			if code != 0 || stderr != "" || !strings.Contains(graph, `"runner_fallback":true`) ||
				!hasRunnerFallbackDiagnostic(t, []byte(graph)) {
				t.Fatalf("stored graph: code=%d output=%s stderr=%s", code, graph, stderr)
			}
			code, _, stderr = logInvocation(t, dir, "graph", result.Data.ID)
			if code != 0 || !strings.Contains(stderr, "plan.runner.fallback") {
				t.Fatalf("stored text graph: code=%d stderr=%s", code, stderr)
			}
		})
	}
}

func TestCLITaggedImageJobUsesAutomaticOCI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	dir, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "job:\n  tags: [new-runner]\n  image: alpine:3.20\n  script: echo container\n",
	})
	trace := filepath.Join(dir, "runtime-calls")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" >> %q\n", trace)
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	code, output, stderr := execute("run", "--runners=")
	calls, err := os.ReadFile(trace)
	if code != 0 || err != nil || !bytes.Contains(calls, []byte("alpine:3.20")) ||
		!hasRunnerFallbackDiagnostic(t, output) {
		t.Fatalf("automatic OCI: code=%d output=%s stderr=%s calls=%s err=%v", code, output, stderr, calls, err)
	}
}

func TestCLISimulatedTaggedJobUsesFallback(t *testing.T) {
	_, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "variables: {RUNNER: new-runner}\ndefault: {tags: [$RUNNER]}\njob:\n  script: echo should-not-run\n",
	})
	code, output, _ := execute("run", "--simulate", "--runners=")
	if code != 0 || !bytes.Contains(output, []byte(`"simulated":true`)) ||
		!hasRunnerFallbackDiagnostic(t, output) || strings.Contains(string(output), `"status":"blocked"`) {
		t.Fatalf("simulated fallback: code=%d output=%s", code, output)
	}
}

func TestCLIConfiguredRunnerFallbackPolicy(t *testing.T) {
	dir, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "job:\n  tags: [shell]\n  script: echo ran-automatically\n",
		"runners.yaml":   "runners:\n  isolated:\n    executor: shell\n    concurrency: 1\n    tags: [other]\n",
	})
	code, output, stderr := execute("plan", "--runners", "runners.yaml")
	if code != 0 || stderr != "" || !strings.Contains(string(output), `"status":"blocked"`) ||
		!hasRunnerDiagnosticCode(t, output, "plan.runner.no_match") ||
		hasRunnerDiagnosticCode(t, output, "plan.runner.fallback") {
		t.Fatalf("unmatched configured profile should remain strict: code=%d output=%s stderr=%s", code, output, stderr)
	}
	code, output, _ = execute("run", "--runners", "runners.yaml")
	if code != 1 || !bytes.Contains(output, []byte(`"outcome":"incomplete"`)) ||
		!bytes.Contains(output, []byte(`"status":"blocked"`)) ||
		hasRunnerDiagnosticCode(t, output, "plan.runner.fallback") {
		t.Fatalf("strict unmatched run: code=%d output=%s", code, output)
	}

	fallback := "fallback_to_auto: true\n" +
		"runners:\n  isolated:\n    executor: shell\n    concurrency: 1\n    tags: [other]\n"
	if err := os.WriteFile(filepath.Join(dir, "runners.yaml"), []byte(fallback), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr = execute("plan", "--runners", "runners.yaml")
	if code != 0 || stderr != "" || strings.Contains(string(output), `"status":"blocked"`) ||
		!hasRunnerDiagnosticCode(t, output, "plan.runner.fallback") {
		t.Fatalf("fallback-enabled plan: code=%d output=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = execute("run", "--runners", "runners.yaml")
	if code != 0 || !strings.Contains(stderr, "ran-automatically") ||
		strings.Contains(string(output), `"status":"blocked"`) ||
		!hasRunnerDiagnosticCode(t, output, "plan.runner.fallback") {
		t.Fatalf("fallback-enabled run: code=%d output=%s stderr=%s", code, output, stderr)
	}
	code, output, _ = execute("plan", "--runners", "runners.yaml", "--backend", "shell/isolated")
	if code != 0 || !strings.Contains(string(output), `"status":"blocked"`) ||
		hasRunnerDiagnosticCode(t, output, "plan.runner.fallback") {
		t.Fatalf("fallback ignored selected backend: code=%d output=%s", code, output)
	}
}

func TestCLIMatchingConfiguredRunnerIsPreferredWithAutoFallbackEnabled(t *testing.T) {
	_, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "job:\n  tags: [shell]\n  script: echo configured-runner\n",
		"runners.yaml": `fallback_to_auto: true
runners:
  preferred-shell:
    executor: shell
    concurrency: 1
    tags: [shell]
`,
	})
	code, output, stderr := execute("plan", "--runners", "runners.yaml")
	if code != 0 || stderr != "" || !bytes.Contains(output, []byte(`"runner":"preferred-shell"`)) ||
		hasRunnerDiagnosticCode(t, output, "plan.runner.fallback") {
		t.Fatalf("matching configured runner was not preferred: code=%d output=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = execute("run", "--runners", "runners.yaml")
	if code != 0 || !strings.Contains(stderr, "configured-runner") ||
		!bytes.Contains(output, []byte(`"runner":"preferred-shell"`)) ||
		hasRunnerDiagnosticCode(t, output, "plan.runner.fallback") {
		t.Fatalf("matching configured runner did not execute: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestCLIRunnerFallbackDoesNotBypassRestrictionsOrCapabilities(t *testing.T) {
	for _, test := range []struct {
		name     string
		workflow string
		profile  string
		want     string
	}{
		{
			name: "workflow restriction",
			workflow: "workflow: {name: trusted-name}\njob:\n" +
				"  tags: [shell]\n  script: echo must-not-run\n",
			profile: `fallback_to_auto: true
runners:
  restricted:
    executor: shell
    concurrency: 1
    tags: [shell]
    workflows: [not-this-workflow]
`,
			want: "plan.runner.no_match",
		},
		{
			name: "incompatible image",
			workflow: "job:\n  image: alpine:3.20\n" +
				"  tags: [shell]\n  script: echo must-not-run\n",
			profile: `fallback_to_auto: true
runners:
  shell:
    executor: shell
    concurrency: 1
    tags: [shell]
`,
			want: "local.image.unsupported",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, execute := capabilityFixture(t, map[string]string{
				".gitlab-ci.yml": test.workflow,
				"runners.yaml":   test.profile,
			})
			code, output, _ := execute("plan", "--runners", "runners.yaml")
			if code == 0 || !hasRunnerDiagnosticCode(t, output, test.want) ||
				hasRunnerDiagnosticCode(t, output, "plan.runner.fallback") {
				t.Fatalf("configured restriction/capability was bypassed: code=%d output=%s", code, output)
			}
		})
	}
}

func hasRunnerFallbackDiagnostic(t *testing.T, output []byte) bool {
	t.Helper()
	return hasRunnerDiagnosticCode(t, output, "plan.runner.fallback")
}

func hasRunnerDiagnosticCode(t *testing.T, output []byte, code string) bool {
	t.Helper()
	var response struct {
		Diagnostics []workflow.Diagnostic `json:"diagnostics"`
	}
	if err := json.Unmarshal(output, &response); err != nil {
		t.Fatalf("decode diagnostics from %s: %v", output, err)
	}
	for _, diagnostic := range response.Diagnostics {
		if diagnostic.Code == code {
			return true
		}
	}
	return false
}
