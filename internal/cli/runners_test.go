package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/runnerpool"
)

func TestRunnerConfiguration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runners.yaml")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("runners:\n  shell:\n    executor: auto\n    tags: [linux]\n    run_untagged: true\n    concurrency: 2\n    queue_limit: 4\n    queue_timeout: 3s\n    workflows: [test]\n")
	config, err := loadRunners(dir, "runners.yaml")
	if err != nil {
		t.Fatal(err)
	}
	profile := config.profiles()["shell"]
	if profile.Backend != "local" || profile.QueueTimeout != 3*time.Second ||
		profile.Concurrency != 2 || !profile.RunUntagged || len(profile.Tags) != 1 {
		t.Fatalf("profile = %#v", profile)
	}
	write("runners:\n  shell: {executor: auto, concurrency: 1, queue_limit: 2}\n")
	config, err = loadRunners(dir, "runners.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if timeout := config.profiles()["shell"].QueueTimeout; timeout != 8*time.Hour {
		t.Fatalf("default queue timeout = %v, want 8h", timeout)
	}
	for name, data := range map[string]string{
		"unknown":          "runners:\n  shell: {executor: auto, command: touch}\n",
		"duplicate":        "runners:\n  shell: {executor: auto}\n  shell: {executor: auto}\n",
		"duplicate key":    "runners:\n  shell: {executor: auto, executor: auto}\n",
		"negative":         "runners:\n  shell: {executor: auto, concurrency: -1}\n",
		"bad fallback":     "fallback_to_auto: always\nrunners:\n  shell: {executor: auto, concurrency: 1}\n",
		"bad timeout":      "runners:\n  shell: {executor: auto, concurrency: 1, queue_timeout: later}\n",
		"number timeout":   "runners:\n  shell: {executor: auto, concurrency: 1, queue_timeout: 2}\n",
		"extra document":   "runners:\n  shell: {executor: auto}\n---\n{}\n",
		"empty":            "{}",
		"unknown executor": "runners:\n  shell: {executor: absent}\n",
		"unsupported key":  "runners:\n  shell: {backend: local, concurrency: 1}\n",
		"duplicate tags":   "runners:\n  shell: {executor: auto, concurrency: 1, tags: [linux, linux]}\n",
		"zero timeout":     "runners:\n  shell: {executor: auto, concurrency: 1, queue_limit: 2, queue_timeout: 0s}\n",
		"oversize":         strings.Repeat(" ", maxRunnerConfigBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			write(data)
			if _, err := loadRunners(dir, path); err == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
}

func TestAutomaticRunnerPlansHostAndImageJobs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires a Unix executable path")
	}
	dir := t.TempDir()
	fixtures := map[string]string{
		"runners.yaml":   "runners: {mixed: {executor: auto, tags: [local], concurrency: 1}}\n",
		".gitlab-ci.yml": "host: {tags: [local], script: echo host}\ncontainer: {tags: [local], image: alpine:latest, script: echo container}\n",
	}
	for name, contents := range fixtures {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte("must never be executed"), 0700); err != nil {
		t.Fatal(err)
	}
	path := strings.Join([]string{dir, os.Getenv("PATH")}, string(os.PathListSeparator))
	code, output, stderr := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), map[string]string{"PATH": path},
		"plan", "--runners", "runners.yaml", "--format=json")
	if code != 0 || stderr != "" {
		t.Fatalf("plan: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	jobs := document(t, output, code)["data"].(map[string]any)["jobs"].([]any)
	if len(jobs) != 2 {
		t.Fatalf("expected both jobs in plan: %s", output)
	}
	for _, job := range jobs {
		entry := job.(map[string]any)
		if entry["runner"] != "mixed" || entry["executor"] != "auto" || entry["backend"] != "local" {
			t.Fatalf("automatic runner not selected: %s", output)
		}
	}
}

func TestRunnerLeaseCommandFormats(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("runner pool filesystem is supported only on Linux")
	}
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			dir := t.TempDir()
			lookup := func(name string) (string, bool) {
				if name == "XDG_STATE_HOME" {
					return filepath.Join(dir, "state-home"), true
				}
				return "", false
			}
			root, err := settings.RunnerStateRoot(lookup)
			if err != nil {
				t.Fatal(err)
			}
			pool, err := runnerpool.New(root)
			if err != nil {
				t.Fatal(err)
			}
			lease, acquired, err := pool.TryAcquire(context.Background(), runnerpool.Request{
				Runner: "shell", Concurrency: 2, Pool: "shared",
				Capacity:    runnerpool.Budget{CPU: 1000, Memory: 1024},
				Reservation: runnerpool.Budget{CPU: 250, Memory: 256},
				RunID:       "run", JobID: "build", Attempt: 1,
			})
			if err != nil || !acquired || lease == nil {
				t.Fatalf("acquire: acquired=%v err=%v", acquired, err)
			}
			t.Cleanup(func() {
				if err := lease.Quarantine(); err != nil {
					t.Errorf("close test lease: %v", err)
				}
			})
			invoke := func(args ...string) string {
				t.Helper()
				var stdout, stderr bytes.Buffer
				code := Execute(context.Background(), append(args, "--format", format), Options{
					Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"),
					Stdout: &stdout, Stderr: &stderr, LookupEnv: lookup,
				})
				if code != 0 || stderr.Len() != 0 {
					t.Fatalf("%v: code=%d output=%s stderr=%s", args, code, stdout.String(), stderr.String())
				}
				if format == "json" {
					document(t, stdout.String(), code)
				} else if json.Valid(stdout.Bytes()) {
					t.Fatalf("text result is JSON: %s", stdout.String())
				}
				return stdout.String()
			}
			output := invoke("runners", "leases")
			for _, value := range []string{lease.ID(), "shell", "shared", "run", "build"} {
				if !strings.Contains(output, value) {
					t.Errorf("lease listing missing %q: %s", value, output)
				}
			}
			if format == "json" {
				var result struct {
					Data struct {
						Leases []runnerpool.Record `json:"leases"`
					} `json:"data"`
				}
				if err := json.Unmarshal([]byte(output), &result); err != nil {
					t.Fatal(err)
				}
				if len(result.Data.Leases) != 1 || !result.Data.Leases[0].Active ||
					result.Data.Leases[0].Reservation.CPU != 250 {
					t.Fatalf("lease JSON changed: %s", output)
				}
			}
			if err := lease.Quarantine(); err != nil {
				t.Fatal(err)
			}
			output = invoke("runners", "recover", lease.ID(), "--confirm-stopped")
			if !strings.Contains(output, lease.ID()) {
				t.Fatalf("recovery missing lease ID: %s", output)
			}
			if records, err := pool.List(context.Background()); err != nil || len(records) != 0 {
				t.Fatalf("recovery did not remove lease: %+v %v", records, err)
			}
		})
	}
}

func TestCLIRunnersList(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	if runtime.GOOS == "windows" {
		t.Setenv("APPDATA", dir)
	}
	config := `pools:
  shared:
    capacity: {cpu: 4, memory: 4GiB}
runners:
  zulu:
    executor: oci
    concurrency: 3
    tags: [linux, container]
    run_untagged: true
    oci: {runtime: no-such-container-runtime}
  alpha:
    executor: auto
    concurrency: 1
  middle:
    executor: shell
    concurrency: 2
    pool: shared
    resources: {cpu: 1, memory: 1GiB}
`
	if err := os.WriteFile(filepath.Join(dir, "runners.yaml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}

	code, output, stderr := logInvocation(t, dir, "runners", "list", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("list: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	if doc := document(t, output, code); doc["command"] != "nod runners list" {
		t.Fatalf("unexpected command: %v", doc)
	}
	type runner struct {
		Name        string   `json:"name"`
		Executor    string   `json:"executor"`
		Tags        []string `json:"tags"`
		RunUntagged bool     `json:"run_untagged"`
		Concurrency int      `json:"concurrency"`
		Pool        string   `json:"pool"`
	}
	var result struct {
		Data struct {
			Runners []runner `json:"runners"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err)
	}
	want := []runner{
		{Name: "alpha", Executor: "auto", Concurrency: 1},
		{Name: "middle", Executor: "shell", Concurrency: 2, Pool: "shared"},
		{Name: "zulu", Executor: "oci", Tags: []string{"linux", "container"}, RunUntagged: true, Concurrency: 3},
	}
	if !reflect.DeepEqual(result.Data.Runners, want) {
		t.Fatalf("runners = %#v; want %#v", result.Data.Runners, want)
	}
	code, aliasOutput, stderr := logInvocation(t, dir, "runners", "ls", "--format", "json")
	if code != 0 || stderr != "" || aliasOutput != output {
		t.Fatalf("alias: code=%d stdout=%s stderr=%s; want %s", code, aliasOutput, stderr, output)
	}
	code, text, stderr := logInvocation(t, dir, "runners", "list")
	if code != 0 || stderr != "" || json.Valid([]byte(text)) {
		t.Fatalf("text listing: code=%d stdout=%s stderr=%s", code, text, stderr)
	}
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected three runner lines, got %q", text)
	}
	for i, row := range []struct {
		name   string
		values []string
	}{
		{"alpha", []string{"executor=auto", "tags=-", "untagged=false", "concurrency=1", "pool=-"}},
		{"middle", []string{"executor=shell", "tags=-", "untagged=false", "concurrency=2", "pool=shared"}},
		{"zulu", []string{"executor=oci", "tags=linux, container", "untagged=true", "concurrency=3", "pool=-"}},
	} {
		fields := strings.Fields(lines[i])
		if len(fields) == 0 || fields[0] != row.name {
			t.Fatalf("runner order or name in row %q; want %q", lines[i], row.name)
		}
		for _, value := range row.values {
			if !strings.Contains(lines[i], value) {
				t.Errorf("runner %q missing %q in %q", row.name, value, lines[i])
			}
		}
	}
	for _, args := range [][]string{
		{"runners", "list", "--format", "text"},
		{"runners", "ls"},
	} {
		code, got, stderr := logInvocation(t, dir, args...)
		if code != 0 || stderr != "" || got != text {
			t.Fatalf("%v: code=%d stdout=%s stderr=%s; want %s", args, code, got, stderr, text)
		}
	}
	var envOutput, envError bytes.Buffer
	options := Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &envOutput, Stderr: &envError,
		LookupEnv: func(name string) (string, bool) {
			if name == "NOD_FORMAT" {
				return "json", true
			}
			return "", false
		},
	}
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"runners", "list"}, output},
		{[]string{"runners", "list", "--format", "text"}, text},
	} {
		envOutput.Reset()
		envError.Reset()
		code := Execute(context.Background(), test.args, options)
		if code != 0 || envError.Len() != 0 || envOutput.String() != test.want {
			t.Fatalf("%v with NOD_FORMAT=json: code=%d stdout=%s stderr=%s; want %s",
				test.args, code, envOutput.String(), envError.String(), test.want)
		}
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		stateHome := filepath.Join(dir, "state-home")
		var stdout, errorOutput bytes.Buffer
		code = Execute(context.Background(), []string{"runners", "list", "--format", "json"}, Options{
			Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &errorOutput,
			LookupEnv: func(name string) (string, bool) {
				if name == "XDG_STATE_HOME" {
					return stateHome, true
				}
				return "", false
			},
		})
		if code != 0 || errorOutput.Len() != 0 {
			t.Fatalf("list without pool state: code=%d stdout=%s stderr=%s", code, stdout.String(), errorOutput.String())
		}
		if _, err := os.Stat(stateHome); !os.IsNotExist(err) {
			t.Fatalf("listing created runner state: %v", err)
		}
	}
}

func TestCLIRunnersListConfigSelection(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	defaultConfig := "runners:\n  default: {executor: auto, concurrency: 1}\n"
	if err := os.WriteFile(filepath.Join(dir, "runners.yaml"), []byte(defaultConfig), 0600); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(dir, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	explicitConfig := "runners:\n  explicit: {executor: shell, concurrency: 1}\n"
	if err := os.WriteFile(filepath.Join(workspace, "chosen.yaml"), []byte(explicitConfig), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "runners.yaml"), []byte(explicitConfig), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := logInvocation(t, dir, "runners", "ls", "--workspace", workspace,
		"--runners", "chosen.yaml", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(output, `"name":"explicit"`) ||
		strings.Contains(output, `"name":"default"`) {
		t.Fatalf("explicit config: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	document(t, output, code)

	code, output, stderr = logInvocation(t, dir, "runners", "list", "--runners", "", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(output, `"runners":[]`) {
		t.Fatalf("disabled config: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	document(t, output, code)

	code, output, stderr = logInvocation(t, dir, "runners", "list", "--runners", "")
	if code != 0 || stderr != "" || output != "No configured runners\n" {
		t.Fatalf("empty text listing: code=%d stdout=%q stderr=%q", code, output, stderr)
	}

	var stdout, errorOutput bytes.Buffer
	code = Execute(context.Background(), []string{"runners", "list", "--format", "json"}, Options{
		Dir: workspace, UserConfig: filepath.Join(dir, "other", "config.yaml"), Stdout: &stdout, Stderr: &errorOutput,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code != 0 || errorOutput.Len() != 0 || !strings.Contains(stdout.String(), `"runners":[]`) {
		t.Fatalf("missing default: code=%d stdout=%s stderr=%s", code, stdout.String(), errorOutput.String())
	}
	document(t, stdout.String(), code)
}

func TestDefaultRunnerYMLSelectionAndTrust(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	yml := filepath.Join(dir, "runners.yml")
	yaml := filepath.Join(dir, "runners.yaml")
	write := func(path, name string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("runners:\n  "+name+": {executor: auto, concurrency: 1}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(yml, "alternate")
	code, output, stderr := logInvocation(t, dir, "runners", "list", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(output, `"name":"alternate"`) {
		t.Fatalf("yml default: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = logInvocation(t, dir, "runners", "list", "--runners", "runners.yaml", "--format", "json")
	if code != 2 || stderr != "" || !strings.Contains(output, "inspect runner configuration") {
		t.Fatalf("explicit missing yaml: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	write(yaml, "preferred")
	code, output, stderr = logInvocation(t, dir, "runners", "list", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(output, `"name":"preferred"`) || strings.Contains(output, `"name":"alternate"`) {
		t.Fatalf("yaml precedence: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Chmod(yaml, 0644); err != nil {
		t.Fatal(err)
	}
	code, output, stderr = logInvocation(t, dir, "runners", "list", "--format", "json")
	if code != 2 || stderr != "" || !strings.Contains(output, "user runner configuration must be private") {
		t.Fatalf("untrusted preferred yaml: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	if err := os.Remove(yaml); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(yml, 0644); err != nil {
		t.Fatal(err)
	}
	code, output, stderr = logInvocation(t, dir, "runners", "list", "--format", "json")
	if code != 2 || stderr != "" || !strings.Contains(output, "user runner configuration must be private") {
		t.Fatalf("untrusted yml: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	if err := os.Remove(yml); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(dir, "target"), "target")
	if err := os.Symlink(filepath.Join(dir, "target"), yml); err != nil {
		t.Fatal(err)
	}
	code, output, stderr = logInvocation(t, dir, "runners", "list", "--format", "json")
	if code != 2 || stderr != "" || !strings.Contains(output, "regular file, not a symlink") {
		t.Fatalf("symlink yml: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	if err := os.Remove(yml); err != nil {
		t.Fatal(err)
	}
	write(yml, "alternate")
	if err := os.Symlink(filepath.Join(dir, "missing"), yaml); err != nil {
		t.Fatal(err)
	}
	code, output, stderr = logInvocation(t, dir, "runners", "list", "--format", "json")
	if code != 2 || stderr != "" || !strings.Contains(output, "regular file, not a symlink") {
		t.Fatalf("dangling preferred yaml: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
}

func TestCLIRunnersListTextSanitizesControlSequences(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runners.yaml")
	config := `runners:
  "runner name\x1b[31mred":
    executor: auto
    tags: ["tag value\x1b[31mred"]
    concurrency: 1
`
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	code, text, stderr := logInvocation(t, dir, "runners", "list", "--runners", path)
	if code != 0 || stderr != "" || strings.Contains(text, "\x1b") ||
		!strings.Contains(text, "runner namered") || !strings.Contains(text, "tag valuered") {
		t.Fatalf("text listing: code=%d stdout=%q stderr=%q", code, text, stderr)
	}

	code, output, stderr := logInvocation(t, dir, "runners", "list", "--runners", path, "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("JSON listing: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	var result struct {
		Data struct {
			Runners []struct {
				Name string   `json:"name"`
				Tags []string `json:"tags"`
			} `json:"runners"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data.Runners) != 1 || result.Data.Runners[0].Name != "runner name\x1b[31mred" ||
		!reflect.DeepEqual(result.Data.Runners[0].Tags, []string{"tag value\x1b[31mred"}) {
		t.Fatalf("JSON did not preserve runner configuration: %s", output)
	}
}

func TestCLIRunnersListErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "runners.yaml")
	if err := os.WriteFile(config, []byte("runners: {broken: {executor: shell, concurrency: 0}}"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{"missing explicit file", []string{"--runners", "missing.yaml"}, "inspect runner configuration"},
		{"invalid default file", nil, "requires positive concurrency"},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := append([]string{"runners", "list", "--format", "json"}, test.args...)
			code, output, stderr := logInvocation(t, dir, args...)
			if code != 2 || stderr != "" || !strings.Contains(output, test.want) {
				t.Fatalf("code=%d stdout=%s stderr=%s", code, output, stderr)
			}
			document(t, output, code)
		})
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.WriteFile(config, []byte("runners: {valid: {executor: auto, concurrency: 1}}"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(config, 0644); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := logInvocation(t, dir, "runners", "list", "--format", "json")
	if code != 2 || stderr != "" || !strings.Contains(output, "user runner configuration must be private") {
		t.Fatalf("untrusted default: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = logInvocation(t, dir, "runners", "list", "--runners", config, "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(output, `"name":"valid"`) {
		t.Fatalf("explicitly trusted config: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
}
