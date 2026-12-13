package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/filelock"
	"github.com/spf13/cobra"
)

func TestRunnerConfigCommands(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(dir, "config.yaml")
	path := filepath.Join(dir, "runners.yaml")
	invoke := func(success bool, args ...string) string {
		t.Helper()
		code, out, stderr := configInvocation(t, dir, user, nil, args...)
		if (code == 0) != success {
			t.Fatalf("%v: code %d stdout %s stderr %s", args, code, out, stderr)
		}
		return out + stderr
	}
	out := invoke(true, "runners", "add", "local", "--format=json")
	var result struct {
		Data struct {
			Path    string `json:"path"`
			Warning string `json:"warning"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || result.Data.Path != path || result.Data.Warning == "" {
		t.Fatalf("first-run result: %s (%v)", out, err)
	}
	config, err := loadRunners(dir, path)
	if err != nil {
		t.Fatal(err)
	}
	if p := config.Runners["local"]; p.Executor != "auto" || !p.RunUntagged || p.Concurrency != 1 {
		t.Fatalf("unexpected defaults: %+v", p)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("default file permissions: %v %v", info, err)
		}
	}
	invoke(true, "runners", "add", "container", "--executor", "oci", "--tags", "linux,build",
		"--concurrency", "2", "--runtime", "podman", "--default-image", "alpine:3.21", "--platform", "linux/amd64")
	invoke(true, "runners", "set", "container", "--tags=", "--run-untagged=false", "--runtime", "docker")
	config, err = loadRunners(dir, path)
	if err != nil {
		t.Fatal(err)
	}
	p := config.Runners["container"]
	if p.Executor != "oci" || len(p.Tags) != 0 || p.RunUntagged || p.OCI.Runtime != "docker" ||
		p.OCI.DefaultImage != "alpine:3.21" || p.OCI.Platform != "linux/amd64" {
		t.Fatalf("unexpected OCI profile: %+v / %+v", p, p.OCI)
	}
	out = invoke(true, "runners", "show", "container", "--format=json")
	if !strings.Contains(out, `"default_image":"alpine:3.21"`) || !strings.Contains(out, `"path":`) {
		t.Fatalf("show output: %s", out)
	}
	invoke(true, "runners", "set", "container", "--executor", "shell")
	config, err = loadRunners(dir, path)
	if err != nil {
		t.Fatal(err)
	}
	if p := config.Runners["container"]; p.Executor != "shell" || p.OCI != nil {
		t.Fatalf("executor switch left OCI options: %+v", p)
	}
	invoke(true, "runners", "set", "container", "--executor", "oci", "--runtime", "podman")
	invoke(true, "runners", "set", "container", "--runtime=")
	invoke(true, "runners", "set", "container", "--executor", "auto")
	config, err = loadRunners(dir, path)
	if err != nil {
		t.Fatal(err)
	}
	if p := config.Runners["container"]; p.Executor != "auto" || p.OCI != nil {
		t.Fatalf("executor switch after clearing OCI option: %+v", p)
	}
	invoke(true, "runners", "fallback", "--auto=true")
	config, err = loadRunners(dir, path)
	if err != nil || !config.FallbackToAuto {
		t.Fatalf("fallback not enabled: %+v %v", config, err)
	}
	invoke(true, "runners", "fallback", "--auto=false")
	config, err = loadRunners(dir, path)
	if err != nil || config.FallbackToAuto {
		t.Fatalf("fallback not disabled: %+v %v", config, err)
	}
	invoke(false, "runners", "remove", "local", "--non-interactive")
	invoke(true, "runners", "remove", "local", "--yes")
	invoke(false, "runners", "remove", "container", "--yes")
	invoke(false, "runners", "add", "container")
	invoke(false, "runners", "set", "missing", "--concurrency", "2")
	invoke(false, "runners", "add", "--interactive", "--non-interactive")
}

func TestRunnerConfigRejectsUnsafeDefault(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission and symlink checks")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "runners.yaml")
	target := filepath.Join(dir, "target.yaml")
	original := []byte("runners:\n  local: {executor: auto, concurrency: 1}\n")
	if err := os.WriteFile(target, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := configInvocation(t, dir, filepath.Join(dir, "config.yaml"), nil,
		"runners", "set", "local", "--concurrency", "2")
	if code == 0 {
		t.Fatalf("accepted symlink: %s %s", out, stderr)
	}
	data, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(data, original) {
		t.Fatalf("target changed: %s %v", data, err)
	}
}

func TestRunnerConfigPreservesAdvancedOptions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mount fixture uses Unix absolute paths")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "custom.yaml")
	const original = `# Trusted settings
pools:
  workstation:
    capacity: {cpu: 4, memory: 4GiB}
runners:
  build:
    executor: oci
    concurrency: 1 # keep this comment
    tags: [build]
    pool: workstation
    resources: {cpu: 1, memory: 1GiB}
    limits: {cpu: 1, memory: 1GiB}
    oci:
      mounts:
        - source: /tools
          target: /tools
`
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(t.TempDir(), "config.yaml")
	invoke := func(args ...string) (int, string) {
		t.Helper()
		code, out, stderr := configInvocation(t, dir, user, nil, args...)
		return code, out + stderr
	}
	code, out := invoke("runners", "set", "build", "--runners", "custom.yaml", "--concurrency", "2", "--runtime", "podman")
	if code != 0 {
		t.Fatalf("set: %s", out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"# Trusted settings", "# keep this comment", "workstation", "mounts:", "/tools"} {
		if !strings.Contains(string(data), s) {
			t.Fatalf("lost %q: %s", s, data)
		}
	}
	if _, err := loadRunners(dir, path); err != nil {
		t.Fatal(err)
	}
	before := string(data)
	if code, out = invoke("runners", "set", "build", "--runners", "custom.yaml", "--executor", "shell"); code != 2 || !strings.Contains(out, "advanced OCI settings") {
		t.Fatalf("advanced OCI settings not protected: %d %s", code, out)
	}
	for _, args := range [][]string{
		{"runners", "set", "build", "--runners", "custom.yaml", "--concurrency", "0"},
		{"runners", "set", "build", "--runners", "custom.yaml", "--executor", "auto"},
		{"runners", "add", "other", "--runners", "missing.yaml"},
		{"runners", "add", "other", "--runners="},
	} {
		if code, out = invoke(args...); code == 0 {
			t.Fatalf("unexpected success %v: %s", args, out)
		}
		after, err := os.ReadFile(path)
		if err != nil || string(after) != before {
			t.Fatalf("invalid edit changed file: %v", err)
		}
	}
}

func TestRunnerConfigDefaultSelectionAndAliases(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(dir, "config.yaml")
	path := filepath.Join(dir, "runners.yml")
	content := "runners:\n  local: {executor: auto, concurrency: 1}\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := configInvocation(t, dir, user, nil, "runners", "set", "local", "--concurrency", "3")
	if code != 0 {
		t.Fatalf("set yml: %s %s", out, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "runners.yaml")); !os.IsNotExist(err) {
		t.Fatalf("unexpected yaml file: %v", err)
	}
	if err := os.WriteFile(path, []byte("runners:\n  local: &local {executor: auto, concurrency: 1}\n  other: *local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	code, out, stderr = configInvocation(t, dir, user, nil, "runners", "show", "other")
	if code != 0 || !strings.Contains(out, "executor: auto") || !strings.Contains(out, "concurrency: 1") {
		t.Fatalf("show alias: code=%d %s %s", code, out, stderr)
	}
	code, out, stderr = configInvocation(t, dir, user, nil, "runners", "set", "local", "--concurrency", "2")
	after, readErr := os.ReadFile(path)
	if code == 0 || !strings.Contains(out+stderr, "anchors or aliases") || readErr != nil || !bytes.Equal(before, after) {
		t.Fatalf("alias edit: code=%d %s %s read=%v", code, out, stderr, readErr)
	}
}

func TestRunnerConfigExplicitFileUsesTargetLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runners.yaml")
	if err := os.WriteFile(path, []byte("runners:\n  local: {executor: auto, concurrency: 1}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	userDir := filepath.Join(t.TempDir(), "absent")
	user := filepath.Join(userDir, "config.yaml")
	unlock, err := filelock.AcquireInDirectory(dir, runnerLockName)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		code int
		out  string
	}
	done := make(chan result, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		code, out, stderr := configInvocation(t, dir, user, nil,
			"runners", "set", "local", "--runners", path, "--concurrency", "2")
		done <- result{code, out + stderr}
	}()
	<-started
	select {
	case got := <-done:
		if err := unlock(); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("edit did not wait for target lock: %+v", got)
	case <-time.After(150 * time.Millisecond):
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.code != 0 {
			t.Fatalf("edit failed after unlocking: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("edit did not finish after releasing lock")
	}
	if _, err := os.Stat(userDir); !os.IsNotExist(err) {
		t.Fatalf("explicit edit created user configuration directory: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(dir)
		if err != nil || info.Mode().Perm() != 0755 {
			t.Fatalf("target directory permissions changed: %v %v", info, err)
		}
	}
}

func TestRunnerConfigErrorExitCodes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink fixture requires Unix")
	}
	dir := t.TempDir()
	user := filepath.Join(t.TempDir(), "config.yaml")
	path := filepath.Join(dir, "runners.yaml")
	if err := os.WriteFile(path, []byte("runners:\n  local: {executor: auto, concurrency: 1}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := configInvocation(t, dir, user, nil, "runners", "set", "missing", "--runners", path, "--concurrency", "2")
	if code != 2 {
		t.Fatalf("invalid input exit code = %d: %s %s", code, out, stderr)
	}
	if err := os.Remove(filepath.Join(dir, runnerLockName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(dir, runnerLockName)); err != nil {
		t.Fatal(err)
	}
	code, out, stderr = configInvocation(t, dir, user, nil, "runners", "set", "local", "--runners", path, "--concurrency", "2")
	if code != 3 {
		t.Fatalf("lock I/O error exit code = %d: %s %s", code, out, stderr)
	}
}

func TestRunnerConfigCommandsAffectPlacement(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"),
		[]byte("job:\n  tags: [unmatched]\n  script: echo test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"PATH": os.Getenv("PATH")}
	invoke := func(args ...string) string {
		t.Helper()
		code, out, stderr := configInvocation(t, dir, user, env, args...)
		if code != 0 {
			t.Fatalf("%v: %d %s %s", args, code, out, stderr)
		}
		return out
	}
	invoke("runners", "add", "local", "--tags", "different")
	args := []string{"plan", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format=json"}
	if out := invoke(args...); !strings.Contains(out, `"status":"blocked"`) {
		t.Fatalf("unmatched job should be blocked: %s", out)
	}
	invoke("runners", "fallback", "--auto=true")
	if out := invoke(args...); strings.Contains(out, `"status":"blocked"`) {
		t.Fatalf("fallback should allow placement: %s", out)
	}
}

func TestRunnerSetupPrompts(t *testing.T) {
	dir := t.TempDir()
	var output bytes.Buffer
	app := &application{options: Options{
		Dir: dir, UserConfig: filepath.Join(dir, "config.yaml"), Stdin: strings.NewReader("builder\noci\n2\nlinux,build\nfalse\npodman\nalpine:3.21\nlinux/amd64\nyes\n"), Stderr: &output,
	}}
	parent := &cobra.Command{Use: "runners"}
	app.addRunnerConfigCommands(parent)
	cmd, _, err := parent.Find([]string{"add"})
	if err != nil {
		t.Fatal(err)
	}
	name, path, err := app.promptRunner(cmd, "", dir)
	if err != nil || name != "builder" || path != filepath.Join(dir, "runners.yaml") {
		t.Fatalf("setup: %q %q %v", name, path, err)
	}
	for flag, want := range map[string]string{"executor": "oci", "concurrency": "2", "runtime": "podman", "default-image": "alpine:3.21", "platform": "linux/amd64"} {
		if got := cmd.Flags().Lookup(flag).Value.String(); got != want {
			t.Errorf("%s = %q, want %q", flag, got, want)
		}
	}
	if !strings.Contains(output.String(), "None is a sandbox") || !strings.Contains(output.String(), "Save runner") {
		t.Fatalf("setup omitted warning or confirmation: %s", output.String())
	}
}
