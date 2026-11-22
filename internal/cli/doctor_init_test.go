package cli

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type utilityRoundTripper func(*http.Request) (*http.Response, error)

func (f utilityRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestInitDetectsGitLabWithoutExecutingOrOverwriting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".gitlab-ci.yml")
	if err := os.WriteFile(path, []byte("job: {script: touch MUST_NOT_EXIST}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, "init", "--format", "json")
	if code != 0 || !strings.Contains(output, `"frontend":"gitlab"`) {
		t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
	}
	settingsPath := filepath.Join(dir, ".nod.yaml")
	before, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != "version: 1\nfrontend: gitlab\nfile: .gitlab-ci.yml\n" {
		t.Fatalf("unexpected settings: %s", before)
	}
	code, output, _ = configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, "init", "--format", "json")
	if code != 2 || !strings.Contains(output, "already exist") {
		t.Fatalf("second init: code=%d output=%s", code, output)
	}
	after, _ := os.ReadFile(settingsPath)
	if string(after) != string(before) {
		t.Fatal("existing settings changed")
	}
	if _, err := os.Stat(filepath.Join(dir, "MUST_NOT_EXIST")); !os.IsNotExist(err) {
		t.Fatal("init executed workflow")
	}
}

func TestInitRefusesMissingWorkflowAlternateConfigAndSymlink(t *testing.T) {
	for _, name := range []string{"missing workflow", "alternate extension", "dangling symlink"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if name != "missing workflow" {
				if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(`{"jobs":[]}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if name == "alternate extension" {
				if err := os.WriteFile(filepath.Join(dir, ".nod.yml"), []byte("version: 1\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if name == "dangling symlink" {
				if err := os.Symlink("absent", filepath.Join(dir, ".nod.yaml")); err != nil {
					t.Skip(err)
				}
			}
			code, output, _ := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, "init", "--format", "json")
			if code != 2 {
				t.Fatalf("code=%d output=%s", code, output)
			}
			if name != "dangling symlink" {
				if _, err := os.Lstat(filepath.Join(dir, ".nod.yaml")); !os.IsNotExist(err) {
					t.Fatal("init created settings despite refusal")
				}
			}
		})
	}
}

func TestDoctorDoesNotCreateStorageOrRunTools(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "git")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\ntouch '"+filepath.Join(dir, "TOOL_RAN")+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	state := filepath.Join(dir, "absent-state", "nod")
	code, output, stderr := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, "doctor", "--storage-root", state, "--format", "json")
	if code != 0 || !strings.Contains(output, `"checks"`) || !strings.Contains(output, "write access not tested") {
		t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
	}
	for _, path := range []string{state, filepath.Join(dir, "TOOL_RAN")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("doctor created %s", path)
		}
	}
}

func TestDoctorRuntimeProbeAndExplicitRunnerInventory(t *testing.T) {
	for _, exit := range []string{"0", "7"} {
		t.Run("runtime-exit-"+exit, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "runtime-args")
			if err := os.WriteFile(filepath.Join(dir, "podman"), []byte("#!/bin/sh\nprintf '%s' \"$*\" > '"+marker+"'\necho private-tool-output\necho private-tool-output >&2\nexit "+exit+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			profile := filepath.Join(dir, "trusted-runners.yaml")
			if err := os.WriteFile(profile, []byte("runners:\n  test:\n    executor: shell\n    concurrency: 1\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
			code, output, stderr := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, "doctor", "--probe-runtime", "--runners", profile, "--format", "json")
			want := 0
			if exit != "0" {
				want = 2
			}
			if code != want || !strings.Contains(output, `"runners":[{"name":"test","executor":"shell"}]`) || strings.Contains(output+stderr, "private-tool-output") {
				t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
			}
			args, err := os.ReadFile(marker)
			if err != nil || string(args) != "info" {
				t.Fatalf("runtime args=%q err=%v", args, err)
			}
		})
	}
}

func TestGitLabLintRejectsImplicitTrustAndOfflineBeforeNetwork(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte("job: {script: echo safe}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		flags []string
		want  string
	}{
		{nil, "explicitly trusted"},
		{[]string{"--offline"}, "offline"},
		{[]string{"--gitlab-url", "http://example.invalid"}, "HTTPS"},
	} {
		args := append([]string{"gitlab-lint", "--project", "group/project", "--file", ".gitlab-ci.yml", "--format", "json"}, test.flags...)
		code, output, stderr := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, args...)
		if code != 2 || !strings.Contains(output, test.want) {
			t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
		}
	}
}

func TestGitLabLintComparesSelectionAndPreservesServerResultOnLocalFailure(t *testing.T) {
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = utilityRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method != "POST" || request.URL.Host != "gitlab.example" {
			t.Fatalf("unexpected request: %s %s", request.Method, request.URL)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"valid":true,"jobs":[{"name":"test"}],"errors":[],"warnings":[]}`)), Request: request}, nil
	})
	for _, test := range []struct {
		workflow string
		code     int
		want     string
	}{
		{"test: {script: echo safe}\n", 0, `"matching":true`},
		{"other: {script: echo safe}\n", 2, `"only_server":["test"]`},
		{"bad: [\n", 2, `"local_valid":false`},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(test.workflow), 0600); err != nil {
			t.Fatal(err)
		}
		code, output, stderr := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, "gitlab-lint", "--project", "group/project", "--file", ".gitlab-ci.yml", "--gitlab-url", "https://gitlab.example", "--source-host", "gitlab.example", "--storage-root", filepath.Join(dir, "state"), "--format", "json", "--no-git-context")
		if code != test.code || !strings.Contains(output, test.want) || !strings.Contains(output, `"server":{"valid":true`) {
			t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
		}
	}
}
