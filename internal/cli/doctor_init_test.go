package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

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

func TestInitPreservesNormalDiscoveryAndExplicitSelection(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		dir := t.TempDir()
		for _, name := range []string{"nod.workflow.json", ".gitlab-ci.yml", "custom # ci.yml"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		args := []string{"init", "--format=json"}
		wantFile, wantFrontend := "nod.workflow.json", "json"
		if explicit {
			wantFile, wantFrontend = "custom # ci.yml", "gitlab"
			args = append(args, "--file", wantFile, "--frontend", wantFrontend)
		}
		user := filepath.Join(dir, "user.yaml")
		code, output, stderr := configInvocation(t, dir, user, nil, args...)
		if code != 0 || stderr != "" {
			t.Fatalf("init: code=%d stdout=%s stderr=%s", code, output, stderr)
		}
		code, output, stderr = configInvocation(t, dir, user, nil, "config", "list", "--format=json")
		if code != 0 || stderr != "" {
			t.Fatalf("show: code=%d stdout=%s stderr=%s", code, output, stderr)
		}
		got := document(t, output, code)["data"].(map[string]any)["settings"].(map[string]any)
		if got["frontend"] != wantFrontend || got["file"] != filepath.Join(dir, wantFile) {
			t.Fatalf("unexpected workflow after init: %v", got)
		}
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

func TestDoctorUsesDefaultRunnerFileAndResolvesRuntimeName(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "podman")
	if err := os.WriteFile(tool, []byte("should never be executed"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a Unix executable path")
	}
	profile := filepath.Join(dir, "runners.yml")
	if err := os.WriteFile(profile, []byte("runners:\n  test:\n    executor: oci\n    concurrency: 1\n    oci: {runtime: podman}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(dir, "user.yaml")
	code, output, stderr := configInvocation(t, dir, user, map[string]string{"PATH": dir}, "doctor", "--format=json")
	if code != 0 || stderr != "" || !strings.Contains(output, `"runtime":"podman"`) ||
		!strings.Contains(output, `"name":"runner-runtime:test","status":"ok"`) || !strings.Contains(output, profile) {
		t.Fatalf("doctor: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	if err := os.WriteFile(profile, []byte("invalid: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "doctor", "--format=json")
	if code != 2 || !strings.Contains(output, `"name":"runner configuration","status":"error"`) || !strings.Contains(output, profile) {
		t.Fatalf("doctor invalid profile: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
}
