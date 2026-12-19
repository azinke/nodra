package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCLIOCIGitSeedDefaultAndOverrides(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("requires git")
	}
	root, dir := t.TempDir(), t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	git("init", "-q")
	if err := os.Mkdir(filepath.Join(dir, "target"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		".gitignore":  "target/\n",
		"target/host": "host build",
		"tracked":     "source",
		".gitlab-ci.yml": `shell-job:
  tags: [shell]
  script: 'if test -f target/host; then echo shell-present; else echo shell-absent; fi'
container-job:
  tags: [container]
  script: echo container
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".gitignore", "tracked")
	trace := filepath.Join(root, "container-view")
	runtimePath := filepath.Join(root, "runtime")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = run ]; then
  for arg do
    case "$arg" in
      type=bind,source=*,target=/workspace) workspace=${arg#type=bind,source=}; workspace=${workspace%%,target=/workspace} ;;
      *:/workspace:z) workspace=${arg%%:/workspace:z} ;;
    esac
  done
  [ -n "$workspace" ] || exit 78
  for file in target/host .git/HEAD tracked; do
    if [ -f "$workspace/$file" ]; then echo "$file:present"; else echo "$file:absent"; fi
  done > %q
  if git -C "$workspace" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    echo git:working >> %q
  else
    echo git:unavailable >> %q
  fi
fi
`, trace, trace, trace)
	if err := os.WriteFile(runtimePath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`runners:
  shell: {executor: shell, tags: [shell], concurrency: 1}
  container:
    executor: oci
    tags: [container]
    concurrency: 1
    oci: {runtime: %q, default_image: alpine}
`, runtimePath)
	if err := os.WriteFile(filepath.Join(dir, "runners.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, env, config string
		flags             []string
		containerTarget   bool
		metadata          bool
		shellTarget       bool
	}{
		{name: "default", metadata: true, shellTarget: true},
		{name: "copy flag", flags: []string{"--workspace-seed", "copy"}, containerTarget: true, metadata: true, shellTarget: true},
		{name: "copy environment", env: "copy", containerTarget: true, metadata: true, shellTarget: true},
		{name: "copy config", config: "version: 1\nworkspace_seed: copy\n", containerTarget: true, metadata: true, shellTarget: true},
		{name: "explicit git", flags: []string{"--workspace-seed", "git"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			userConfig := filepath.Join(root, test.name+".yaml")
			if test.config != "" {
				if err := os.WriteFile(userConfig, []byte(test.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			lookup := func(name string) (string, bool) {
				if name == "NOD_WORKSPACE_SEED" && test.env != "" {
					return test.env, true
				}
				if name == "NOD_WORKSPACE_SEED" {
					return "", false
				}
				return os.LookupEnv(name)
			}
			var stdout, stderr bytes.Buffer
			args := []string{"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--runners", "runners.yaml",
				"--storage-root", filepath.Join(root, test.name+"-state"), "--no-git-context", "--format", "json"}
			args = append(args, test.flags...)
			code := Execute(context.Background(), args, Options{Dir: dir, UserConfig: userConfig, LookupEnv: lookup, Stdout: &stdout, Stderr: &stderr})
			if code != 0 {
				t.Fatalf("run: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
			}
			view, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			for _, check := range []struct {
				file string
				want bool
			}{{"target/host", test.containerTarget}, {".git/HEAD", test.metadata}, {"tracked", true}} {
				got := strings.Contains(string(view), check.file+":present")
				if got != check.want {
					t.Errorf("%s present = %t, want %t; view=%s", check.file, got, check.want, view)
				}
				if got := strings.Contains(string(view), "git:working"); got != test.metadata {
					t.Errorf("git working = %t, want %t; view=%s", got, test.metadata, view)
				}
			}
			if got := strings.Contains(stderr.String(), "\nshell-present\n"); got != test.shellTarget {
				t.Errorf("shell target present = %t, want %t; stderr=%s", got, test.shellTarget, &stderr)
			}
		})
	}
}

func TestCLIPresetRunnersAndUserDefault(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	dir, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": `variables:
  XDG_CACHE_HOME: /workspace/.cache
shell-job:
  tags: [shell]
  script: '[[ -n "${BASH_VERSION:-}" ]] && echo ran-on-shell'
container-job:
  tags: [container]
  script: echo ran-in-container
`,
	})
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	runtimePath := filepath.Join(dir, "runtime")
	trace := filepath.Join(dir, "runtime-calls")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" >> %q\n", trace)
	if err := os.WriteFile(runtimePath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`runners:
  shell:
    executor: shell
    tags: [shell]
    concurrency: 1
  container:
    executor: oci
    tags: [container]
    concurrency: 1
    limits: {cpu: 1.5, memory: 2GiB}
    oci: {runtime: %q, platform: linux/arm64, default_image: "alpine:3"}
`, runtimePath)
	file := filepath.Join(dir, "runners.yaml")
	if err := os.WriteFile(file, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := execute("plan")
	if code != 0 || !bytes.Contains(output, []byte(`"runner":"shell"`)) ||
		!bytes.Contains(output, []byte(`"runner":"container"`)) {
		t.Fatalf("default runner file: code=%d output=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = execute("run", "--env", "TRACE="+trace, "--concurrency", "2")
	if code != 0 || !strings.Contains(stderr, "ran-on-shell") {
		t.Fatalf("run presets: code=%d output=%s stderr=%s", code, output, stderr)
	}
	calls, err := os.ReadFile(trace)
	if err != nil || !bytes.Contains(calls, []byte("--platform\nlinux/arm64\n")) ||
		!bytes.Contains(calls, []byte("--cpus\n1.5\n")) ||
		!bytes.Contains(calls, []byte("--env\nXDG_CACHE_HOME=/workspace/.cache\n")) ||
		!bytes.Contains(calls, []byte("alpine:3\nsh\n")) {
		t.Fatalf("container options missing: %s %v", calls, err)
	}
	code, output, _ = execute("plan", "--runners", "")
	if code != 0 || bytes.Contains(output, []byte(`"status":"blocked"`)) ||
		!bytes.Contains(output, []byte(`"code":"plan.runner.fallback"`)) {
		t.Fatalf("explicit empty runner selection should use automatic backend: code=%d output=%s", code, output)
	}
	code, output, _ = execute("plan", "--backend", "local")
	if code != 0 || bytes.Contains(output, []byte(`"runner":"shell"`)) ||
		bytes.Contains(output, []byte(`"runner":"container"`)) ||
		!bytes.Contains(output, []byte(`"code":"plan.runner.fallback"`)) {
		t.Fatalf("local backend should skip implicit runner profiles: code=%d output=%s", code, output)
	}
	code, output, _ = execute("run", "--runners", "", "--format", "json")
	if code != 0 || bytes.Contains(output, []byte(`"status":"blocked"`)) ||
		!bytes.Contains(output, []byte(`"code":"plan.runner.fallback"`)) {
		t.Fatalf("run without configured runners did not use automatic backend: code=%d output=%s", code, output)
	}
	code, output, stderr = execute("plan", "--backend", "local", "--runners", file)
	if code != 0 || !bytes.Contains(output, []byte(`"runner":"shell"`)) {
		t.Fatalf("explicit runner file should override local's implicit profile opt-out: code=%d output=%s stderr=%s", code, output, stderr)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	code, output, _ = execute("plan")
	if code == 0 || !bytes.Contains(output, []byte("private")) {
		t.Fatalf("untrusted automatic config was loaded: code=%d output=%s", code, output)
	}
	code, output, stderr = execute("plan", "--runners", file)
	if code != 0 {
		t.Fatalf("explicit config: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestCLIJSONImageUsesExplicitOCIRunner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	dir := t.TempDir()
	runtimePath := filepath.Join(dir, "runtime")
	if err := os.WriteFile(runtimePath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	workflow := `{"version":1,"jobs":[{"id":"job","tags":["container"],"command":{"path":"sh","image":"alpine"}}]}`
	config := fmt.Sprintf("runners:\n  container:\n    executor: oci\n    tags: [container]\n    concurrency: 1\n    oci: {runtime: %q}\n", runtimePath)
	for name, content := range map[string]string{"workflow.json": workflow, "runners.yaml": config} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{
		"run", "--frontend", "json", "--file", "workflow.json", "--runners", "runners.yaml",
		"--storage-root", filepath.Join(dir, "state"), "--format", "json",
	}, Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr})
	if code != 0 || !strings.Contains(stdout.String(), `"runner":"container"`) {
		t.Fatalf("JSON container run: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	if !strings.Contains(stderr.String(), "not a Git repository") {
		t.Fatalf("missing non-Git fallback warning: %s", &stderr)
	}
	t.Run("non-git without git", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		var out, diagnostics bytes.Buffer
		code := Execute(context.Background(), []string{
			"run", "--frontend", "json", "--file", "workflow.json", "--runners", "runners.yaml",
			"--storage-root", filepath.Join(dir, "no-git-state"), "--format", "json",
		}, Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &out, Stderr: &diagnostics})
		if code != 0 || !strings.Contains(diagnostics.String(), "not a Git repository") {
			t.Fatalf("non-Git fallback: code=%d stdout=%s stderr=%s", code, &out, &diagnostics)
		}
	})
	untagged := `{"version":1,"jobs":[{"id":"job","command":{"path":"sh","image":"alpine"}}]}`
	if err := os.WriteFile(filepath.Join(dir, "untagged.json"), []byte(untagged), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = Execute(context.Background(), []string{
		"plan", "--frontend", "json", "--file", "untagged.json", "--runners", "",
		"--storage-root", filepath.Join(dir, "state"), "--format", "json",
	}, Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr})
	if code == 0 || !strings.Contains(stdout.String(), "local.image.unsupported") {
		t.Fatalf("JSON image fell back to the host: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
}

func TestCLIGitLabMatrixPlansOnOCIRunner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	dir, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": `matrix:
  image: alpine:3
  parallel:
    matrix:
      - COMPONENT: [api, worker]
        MODE: [fast, full]
  script: echo "$COMPONENT $MODE"
`,
	})
	runtimePath := filepath.Join(dir, "runtime")
	if err := os.WriteFile(runtimePath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("runners:\n  container:\n    executor: oci\n    concurrency: 1\n    run_untagged: true\n    oci: {runtime: %q}\n", runtimePath)
	if err := os.WriteFile(filepath.Join(dir, "runners.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := execute("plan", "--runners", "runners.yaml")
	if code != 0 || bytes.Count(output, []byte(`"runner":"container"`)) != 4 {
		t.Fatalf("matrix plan: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestCLIOCIRunnerUsesOperatorRuntimeContext(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	dir := t.TempDir()
	trace := filepath.Join(dir, "context")
	runtimePath := filepath.Join(dir, "runtime")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s|%%s|%%s\\n' \"$HOME\" \"$XDG_RUNTIME_DIR\" \"${DOCKER_HOST-unset}\" >> %q\n", trace)
	if err := os.WriteFile(runtimePath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"workflow.json": `{"version":1,"jobs":[{"id":"job","tags":["container"],"command":{"path":"sh","image":"alpine"}}]}`,
		"runners.yaml":  fmt.Sprintf("runners:\n  container:\n    executor: oci\n    tags: [container]\n    concurrency: 1\n    oci: {runtime: %q}\n", runtimePath),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	host := map[string]string{
		"PATH": os.Getenv("PATH"), "HOME": filepath.Join(dir, "home"),
		"XDG_RUNTIME_DIR": filepath.Join(dir, "run"), "DOCKER_HOST": "unix:///untrusted",
	}
	lookup := func(name string) (string, bool) { value, ok := host[name]; return value, ok }
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{
		"run", "--frontend", "json", "--file", "workflow.json", "--runners", "runners.yaml",
		"--storage-root", filepath.Join(dir, "state"), "--workspace-seed", "empty", "--format", "json",
	}, Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), LookupEnv: lookup, Stdout: &stdout, Stderr: &stderr})
	if code != 0 {
		t.Fatalf("OCI runtime context: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), host["HOME"]+"|"+host["XDG_RUNTIME_DIR"]+"|unset") {
		t.Fatalf("unexpected OCI runtime context: %s", data)
	}
}
