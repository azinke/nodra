package oci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

func TestPrefetchCoalescesImagesByRuntimeAndPlatform(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX test runtime")
	}
	backend, trace := serviceTestBackend(t, "")
	backend.offline = false
	backend.defaultImage = "default:latest"
	backend.platform = "linux/amd64"
	job := workflow.Job{
		Action: workflow.Command{Image: "job:latest", ImageOptions: &workflow.ImageOptions{Platform: "arm64/v8"}},
		Steps:  []workflow.Step{{Command: workflow.Command{Image: "builder:latest"}}, {Command: workflow.Command{}}},
		Services: []workflow.Service{
			{Image: "builder:latest"},
			{Image: "builder:latest", Platform: "linux/arm64", PullPolicy: []string{"never"}},
		},
	}
	seen := make(map[string]struct{})
	first, err := backend.Prefetch(context.Background(), job, seen)
	inherited := false
	for _, image := range first {
		inherited = inherited || image.Image == "job:latest" && image.Platform == "linux/arm64/v8"
	}
	if err != nil || len(first) != 3 || !inherited {
		t.Fatalf("pulls = %+v, %v", first, err)
	}
	again, err := backend.Prefetch(context.Background(), job, seen)
	if err != nil || len(again) != 0 {
		t.Fatalf("duplicate pulls = %+v, %v", again, err)
	}
	data, err := os.ReadFile(trace)
	if err != nil || strings.Count(string(data), "<pull>") != 3 {
		t.Fatalf("runtime trace = %q, %v", data, err)
	}
}

func TestPrefetchMatchesCommandRuntimeContextsAndOperatorTrust(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprint(explicit), func(t *testing.T) {
			backend, trace := serviceTestBackend(t, "")
			backend.offline = false
			backend.requireImage = explicit
			backend.environment["DOCKER_HOST"] = "base"
			backend.environment["AUTH_HINT"] = "base-auth"
			if explicit {
				backend.runtimeEnv = map[string]string{"DOCKER_HOST": "operator"}
			}
			script, err := os.ReadFile(backend.runtime)
			if err != nil {
				t.Fatal(err)
			}
			script = bytes.Replace(script, []byte("\texit 0\n"), []byte("printf 'context:%s:%s:%s\\n' \"${DOCKER_HOST-unset}\" \"${AUTH_HINT-unset}\" \"${PROJECT_DIR-unset}\" >> \"$trace\"\n\texit 0\n"), 1)
			if err := os.WriteFile(backend.runtime, script, 0700); err != nil {
				t.Fatal(err)
			}
			job := workflow.Job{Action: workflow.Command{Image: "same", Env: map[string]string{"DOCKER_HOST": "action", "AUTH_HINT": "job-auth", "PROJECT_DIR": workflow.WorkspacePlaceholder}},
				Steps:    []workflow.Step{{Command: workflow.Command{}}, {Command: workflow.Command{Env: map[string]string{"DOCKER_HOST": "step"}}}},
				Hooks:    &workflow.Hooks{PreGetSources: []workflow.Command{{Env: map[string]string{"DOCKER_HOST": "hook"}}}},
				Services: []workflow.Service{{Image: "service", Variables: map[string]string{"AUTH_HINT": "service-auth"}}}}
			seen := make(map[string]struct{})
			pulls, err := backend.Prefetch(context.Background(), job, seen)
			want := 6
			if explicit {
				want = 2
			}
			if err != nil || len(pulls) != want {
				t.Fatalf("pulls: %#v %v", pulls, err)
			}
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			text := string(data)
			if explicit {
				if !strings.Contains(text, "context:operator:base-auth:unset") || strings.Contains(text, "job-auth") {
					t.Fatalf("operator runtime context changed: %s", text)
				}
			} else {
				for _, host := range []string{"action", "step", "hook"} {
					if !strings.Contains(text, "context:"+host+":job-auth:/workspace") {
						t.Fatalf("wrong effective context for %s: %s", host, text)
					}
				}
				if strings.Contains(text, "service-auth") {
					t.Fatalf("service-only variables reached image pull: %s", text)
				}
			}
		})
	}
}

func TestFailureShellWrapperWaitsAndPreservesCommandStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell")
	}
	debug, err := newFailureShell("/bin/sh", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer debug.close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	script := strings.ReplaceAll(failureWrapper, failureMarker, "'"+debug.path+"'")
	command := exec.CommandContext(ctx, debug.shell, "-c", script, "wrapper", "/bin/sh", "-c", "printf command-output; exit 13")
	var stdout bytes.Buffer
	command.Stdout, command.Stdin = &stdout, debug.input
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	for !debug.failed() {
		select {
		case err := <-done:
			t.Fatalf("command exited before the pause: %v", err)
		case <-ctx.Done():
			t.Fatal("command did not reach its failure pause")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := debug.release.Close(); err != nil {
		t.Fatal(err)
	}
	var exitErr *exec.ExitError
	if err := <-done; !errors.As(err, &exitErr) || exitErr.ExitCode() != 13 || stdout.String() != "command-output" {
		t.Fatalf("command after pause = %v, output %q", err, stdout.String())
	}
	arguments := debug.arguments(nil, []string{"custom", "job", "one two"}, "image:tag", false, false)
	if got := arguments[len(arguments)-3:]; strings.Join(got, "|") != "custom|job|one two" || !filepath.IsAbs(debug.path) {
		t.Fatalf("wrapper changed original argv: %v", arguments)
	}
}

func TestOCIShellWrappersSupportZsh(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	for _, test := range []struct {
		name    string
		wrapper string
	}{
		{"retention", retentionWrapper},
		{"failure pause", failureWrapper},
	} {
		t.Run(test.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "status")
			// Pass the path as argv[0] so spaces in the test directory
			// never become part of the shell program.
			script := strings.ReplaceAll(test.wrapper, failureMarker, `"$0"`)
			command := exec.Command(zsh, "-f", "-c", script, marker, zsh, "-f", "-c", "exit 13")
			var exitErr *exec.ExitError
			output, err := command.CombinedOutput()
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 13 {
				t.Fatalf("wrapper exit = %v, want exit status 13: %s", err, output)
			}
			status, err := os.ReadFile(marker)
			if err != nil || string(status) != "13\n" {
				t.Fatalf("command completion marker = %q, %v", status, err)
			}
		})
	}
}
