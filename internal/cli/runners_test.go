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
	write("runners:\n  shell:\n    backend: local\n    tags: [linux]\n    run_untagged: true\n    concurrency: 2\n    queue_limit: 4\n    queue_timeout: 3s\n    workflows: [test]\n")
	config, err := loadRunners(dir, "runners.yaml")
	if err != nil {
		t.Fatal(err)
	}
	profile := config.profiles()["shell"]
	if profile.QueueTimeout != 3*time.Second || profile.Concurrency != 2 || !profile.RunUntagged || len(profile.Tags) != 1 {
		t.Fatalf("profile = %#v", profile)
	}
	for name, data := range map[string]string{
		"unknown":         "runners:\n  shell: {backend: local, command: touch}\n",
		"duplicate":       "runners:\n  shell: {backend: local}\n  shell: {backend: local}\n",
		"duplicate key":   "runners:\n  shell: {backend: local, backend: local}\n",
		"negative":        "runners:\n  shell: {backend: local, concurrency: -1}\n",
		"bad timeout":     "runners:\n  shell: {backend: local, concurrency: 1, queue_timeout: later}\n",
		"number timeout":  "runners:\n  shell: {backend: local, concurrency: 1, queue_timeout: 2}\n",
		"extra document":  "runners:\n  shell: {backend: local}\n---\n{}\n",
		"empty":           "{}",
		"unknown backend": "runners:\n  shell: {backend: absent}\n",
		"duplicate tags":  "runners:\n  shell: {backend: local, concurrency: 1, tags: [linux, linux]}\n",
		"unbounded queue": "runners:\n  shell: {backend: local, concurrency: 1, queue_limit: 2}\n",
		"oversize":        strings.Repeat(" ", maxRunnerConfigBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			write(data)
			if _, err := loadRunners(dir, path); err == nil {
				t.Fatal("invalid configuration accepted")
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
    backend: local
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
		Backend     string   `json:"backend"`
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
		{Name: "alpha", Backend: "local", Concurrency: 1},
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
	code, text, stderr := logInvocation(t, dir, "runners", "list", "--format", "text")
	if code != 0 || stderr != "" || !strings.Contains(text, "alpha") ||
		!strings.Contains(text, "middle") || !strings.Contains(text, "zulu") {
		t.Fatalf("text listing: code=%d stdout=%s stderr=%s", code, text, stderr)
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
	defaultConfig := "runners:\n  default: {backend: local, concurrency: 1}\n"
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
	if err := os.WriteFile(config, []byte("runners: {valid: {backend: local, concurrency: 1}}"), 0644); err != nil {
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
