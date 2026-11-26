package oci

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestImageOptionsUsePullFallbackAndStreamJobScript(t *testing.T) {
	for _, test := range []struct {
		name        string
		entrypoint  []string
		auto        bool
		commandPath string
	}{
		{name: "default", auto: true, commandPath: "bash"},
		{name: "reset", entrypoint: []string{""}, auto: true, commandPath: "bash"},
		{name: "wrapper", entrypoint: []string{"/entrypoint", "--flag"}, commandPath: "/bin/sh"},
	} {
		t.Run(test.name, func(t *testing.T) {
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
				Path: test.commandPath, Args: []string{"-e", "-c", "printf example"}, Image: "builder", ImageEntrypoint: test.entrypoint,
				ImageOptions:  &workflow.ImageOptions{Platform: "arm64/v8", User: "1000:1000", PullPolicy: []string{"always", "if-not-present"}, ShellStdin: true},
				UseImageShell: test.auto,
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
			shell := test.commandPath
			if test.auto {
				shell = "sh"
			}
			entrypoint := test.entrypoint
			command := []string{"builder", shell}
			if len(entrypoint) > 0 {
				command = append([]string{"--entrypoint", entrypoint[0], "builder"}, entrypoint[1:]...)
				command = append(command, shell)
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
			plainScript := "set -e\n: | eval 'printf example'\n"
			if err != nil || !strings.Contains(string(data), plainScript) || !test.auto && string(data) != plainScript {
				t.Fatalf("job stdin = %q, %v", data, err)
			}
		})
	}
}

func TestImageDefaultShellFromEnvironmentOrPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shells")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	pathBash := filepath.Join(bin, "bash")
	if err := os.Symlink(bash, pathBash); err != nil {
		t.Fatal(err)
	}
	shOnly := t.TempDir()
	if err := os.Symlink("/bin/sh", filepath.Join(shOnly, "sh")); err != nil {
		t.Fatal(err)
	}
	imageShell := filepath.Join(bin, "image shell")
	if err := os.Symlink("/bin/sh", imageShell); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, path, shell, want string }{
		{name: "image shell before bash", path: bin, shell: imageShell, want: imageShell},
		{name: "bash on PATH", path: bin, want: pathBash},
		{name: "sh fallback", path: shOnly, want: "sh"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := exec.Command("/bin/sh")
			command.Args[0] = "sh"
			command.Env = []string{"PATH=" + test.path}
			if test.shell != "" {
				command.Env = append(command.Env, "SHELL="+test.shell)
			}
			command.Stdin = strings.NewReader(imageDefaultShellScript(stdinShellCommand(`if read -r line; then exit 99; fi
IFS= read -r line <<'END'
NODRA_JOB_SCRIPT
END
printf '%s\n' "$0" "$line"
exit 13`, true)))
			output, err := command.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 13 || string(output) != test.want+"\nNODRA_JOB_SCRIPT\n" {
				t.Fatalf("image script output = %q, exit = %v", output, err)
			}
		})
	}
}

func TestCancelImageDefaultShellSignalsRuntime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses POSIX signals")
	}
	dir := t.TempDir()
	runtimePath := filepath.Join(dir, "runtime")
	if err := os.WriteFile(runtimePath, []byte(`#!/bin/sh
[ "$1" = run ] || exit 0
trap 'echo term; exit 143' TERM
trap 'echo int; exit 130' INT
echo ready
while :; do /bin/sleep 0.01; done
`), 0700); err != nil {
		t.Fatal(err)
	}
	backend, err := New(&localBackend{}, Options{Workspace: dir, Runtime: runtimePath})
	if err != nil {
		t.Fatal(err)
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	defer write.Close()
	if err := read.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		job := workflow.Job{ID: "image", Action: workflow.Command{
			Path: "bash", Args: []string{"-e", "-c", "sleep 30"}, Image: "builder",
			ImageOptions: &workflow.ImageOptions{ShellStdin: true}, UseImageShell: true,
		}}
		_, err := backend.Execute(ctx, engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: write})
		done <- err
	}()
	output := bufio.NewReader(read)
	ready, readErr := output.ReadString('\n')
	cancel()
	if runErr := <-done; !errors.Is(runErr, context.Canceled) || readErr != nil || ready != "ready\n" {
		t.Fatalf("runtime ready = %q, read error = %v, run error = %v", ready, readErr, runErr)
	}
	if signal, err := output.ReadString('\n'); err != nil || signal != "term\n" {
		t.Fatalf("runtime received %q, want TERM: %v", signal, err)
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
