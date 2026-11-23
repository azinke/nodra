package oci

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestImageOptionsUsePullFallbackAndStreamJobScript(t *testing.T) {
	for name, entrypoint := range map[string][]string{
		"default": nil, "reset": {""}, "wrapper": {"/entrypoint", "--flag"},
	} {
		t.Run(name, func(t *testing.T) {
			backend, trace := serviceTestBackend(t, "pull-fail")
			backend.offline = false
			backend.platform = "linux/amd64"
			runtime, err := os.ReadFile(backend.runtime)
			if err != nil {
				t.Fatal(err)
			}
			runtime = bytes.Replace(runtime, []byte("if [ \"$1\" = inspect ]; then"), []byte(`if [ "$1" = image ] && [ "$3" = --format ]; then
				printf '{"Os":"linux","Architecture":"arm64","Variant":"v8"}\n'
				exit 0
			fi
			if [ "$1" = run ]; then /bin/cat > "$trace.stdin"; fi
			if [ "$1" = inspect ]; then`), 1)
			if err := os.WriteFile(backend.runtime, runtime, 0700); err != nil {
				t.Fatal(err)
			}
			action := workflow.Command{
				Path: "sh", Args: []string{"-e", "-c", "printf example"}, Image: "builder", ImageEntrypoint: entrypoint,
				ImageOptions: &workflow.ImageOptions{Platform: "arm64/v8", User: "1000:1000", PullPolicy: []string{"always", "if-not-present"}, ShellStdin: true},
			}
			result, err := backend.Execute(context.Background(), engine.JobInvocation{
				Job: workflow.Job{ID: "image", Action: action}, Workspace: t.TempDir(), Identity: engine.JobIdentity{RunID: "image"},
			}, engine.JobOutput{})
			if err != nil || result.ExitCode != 0 || result.FailureKind != "" {
				t.Fatalf("execute = %+v, %v", result, err)
			}
			calls, _ := serviceCalls(t, trace)
			if len(calls) != 5 || !reflect.DeepEqual(calls[1], []string{"pull", "--platform", "linux/arm64/v8", "builder"}) ||
				!reflect.DeepEqual(calls[2], []string{"image", "inspect", "--format", "{{json .}}", "builder"}) {
				t.Fatalf("pull fallback calls = %q", calls)
			}
			command := []string{"builder", "sh"}
			if len(entrypoint) > 0 {
				command = append([]string{"--entrypoint", entrypoint[0], "builder"}, entrypoint[1:]...)
				command = append(command, "sh")
			}
			run := calls[3]
			if !reflect.DeepEqual(run[len(run)-len(command):], command) {
				t.Fatalf("entrypoint = %q, want suffix %q", run, command)
			}
			args := strings.Join(run, "\n") + "\n"
			for _, option := range []string{"--pull=never\n", "--platform\nlinux/arm64/v8\n", "--user\n1000:1000\n", "--interactive\n"} {
				if !strings.Contains(args, option) {
					t.Fatalf("missing option %q in %q", option, run)
				}
			}
			if strings.Contains(args, "printf example") || len(entrypoint) == 0 && strings.Contains(args, "--entrypoint") {
				t.Fatalf("unexpected argument in %q", run)
			}
			data, err := os.ReadFile(trace + ".stdin")
			if err != nil || string(data) != "set -e\n: | eval 'printf example'\n" {
				t.Fatalf("job stdin = %q, %v", data, err)
			}
		})
	}
}

func TestImageScriptReadsEmptyStdinAndKeepsItsStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell")
	}
	script := stdinShellCommand("if read -r value; then exit 99; fi\nprintf '%s' 'ok'\nexit 13", true)
	command := exec.Command("/bin/sh")
	command.Stdin = strings.NewReader(script)
	output, err := command.Output()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 13 || string(output) != "ok" {
		t.Fatalf("container shell = %q, %v", output, err)
	}
}

func TestImageScriptCanPauseInFailureShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell")
	}
	debug, err := newFailureShell("/bin/sh", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer debug.close()
	if err := debug.stageScript("printf example; exit 13\n", false); err != nil {
		t.Fatal(err)
	}
	// Reproduce the mounted paths in this host-side shell.
	wrapper := failureStdinWrapper(false)
	data := make([]byte, len(wrapper))
	if _, err := debug.input.Read(data); err != nil || string(data) != wrapper {
		t.Fatalf("staged wrapper = %q, %v", data, err)
	}
	wrapper = strings.NewReplacer(failureMarker, "'"+debug.path+"'", failureScript, "'"+debug.script+"'").Replace(wrapper)
	if _, err := debug.release.WriteString(wrapper); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, debug.shell)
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
			t.Fatalf("container shell exited before the failure pause: %v", err)
		case <-ctx.Done():
			t.Fatal("container shell did not enter the failure pause")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := debug.release.Close(); err != nil {
		t.Fatal(err)
	}
	var exitErr *exec.ExitError
	if err := <-done; !errors.As(err, &exitErr) || exitErr.ExitCode() != 13 || stdout.String() != "example" {
		t.Fatalf("container shell after pause = %v, output %q", err, stdout.String())
	}
}
