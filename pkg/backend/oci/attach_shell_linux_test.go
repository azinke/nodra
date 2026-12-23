//go:build linux

package oci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/liveattach"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestWaitContainerReadyBacksOff(t *testing.T) {
	runtimePath := filepath.Join(t.TempDir(), "runtime")
	script := `#!/bin/sh
printf '.\n' >> "$0.calls"
if read -r first && read -r second && read -r third && read -r fourth; then
  echo true
fi < "$0.calls"
`
	if err := os.WriteFile(runtimePath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ready := make(chan struct{})
	started := time.Now()
	waitContainerReady(ctx, runtimePath, nil, "container", ready)
	select {
	case <-ready:
	default:
		t.Fatal("container readiness was not detected")
	}
	const minimum = (25 + 50 + 100 + 200) * time.Millisecond
	if elapsed := time.Since(started); elapsed < minimum {
		t.Fatalf("four probes took %v, want at least %v", elapsed, minimum)
	}
}

func TestOCICommandExitWaitsForAttachedShell(t *testing.T) {
	root, err := os.MkdirTemp(".", "attach-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	socketDir := filepath.Join(root, "ipc")
	server, err := liveattach.NewServer(socketDir)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	runtimePath := filepath.Join(root, "runtime")
	script := `#!/bin/sh
case "$1" in
inspect) printf 'true\n' ;;
exec)
  if [ "$2" = --interactive ]; then
    cd "${0%/*}" && exec /bin/sh -i
  fi ;;
esac
`
	if err := os.WriteFile(runtimePath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	// Use a wider failure window than the test context, so a deadline
	// cannot be mistaken for the explicit shell exit.
	debug, err := newFailureShell("/bin/sh", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer debug.close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wrapper := strings.ReplaceAll(retentionWrapper, failureMarker, "'"+debug.path+"'")
	command := exec.CommandContext(ctx, debug.shell, "-c", wrapper, "wrapper", "/bin/sh", "-c",
		"while [ ! -f release ]; do /bin/sleep 0.01; done; exit 13")
	command.Dir, command.Stdin = root, debug.input
	backend := &Backend{attach: server, keepAttachedShell: true}
	identity := engine.JobIdentity{RunID: "run", JobID: "image", Attempt: 1}
	done := make(chan error, 1)
	defer func() {
		cancel()
		<-done
	}()
	go func() {
		defer close(done)
		done <- backend.runAttachable(ctx, command, runtimePath, nil, "container", "/workspace", identity, new(atomic.Bool), debug, nil)
	}()
	waitForAttempts := func(want int) {
		t.Helper()
		for {
			attempts, err := liveattach.List(ctx, socketDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(attempts) == want {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("live attempt count = %d, want %d", len(attempts), want)
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	waitForAttempts(1)
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer writer.Close()
	shellDone := make(chan error, 1)
	go func() { shellDone <- liveattach.AttachIdentity(ctx, socketDir, identity, "", input, nil, nil) }()
	if _, err := writer.WriteString("printf ready > shell-ready\n"); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(root, "shell-ready")); err == nil {
			break
		}
		select {
		case err := <-shellDone:
			t.Fatalf("shell finished before the job: %v", err)
		case <-ctx.Done():
			t.Fatal("shell did not start")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := os.WriteFile(filepath.Join(root, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(0)
	select {
	case err := <-done:
		t.Fatalf("job finished before attached shell exited: %v", err)
	default:
	}
	if _, err := writer.WriteString("printf retained > after-exit; exit\n"); err != nil {
		t.Fatal(err)
	}
	if err := <-shellDone; err != nil {
		t.Fatalf("attached shell: %v", err)
	}
	var status *exec.ExitError
	if err := <-done; !errors.As(err, &status) || status.ExitCode() != 13 {
		t.Fatalf("command result after shell exit: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "after-exit")); err != nil || string(data) != "retained" {
		t.Fatalf("attached shell could not act after command exit: %q, %v", data, err)
	}
}

func TestOCICommandCompletionDoesNotWaitForReadinessProbe(t *testing.T) {
	root, err := os.MkdirTemp(".", "attach-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	server, err := liveattach.NewServer(filepath.Join(root, "ipc"))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	runtimePath := filepath.Join(root, "runtime")
	if err := os.WriteFile(runtimePath, []byte(`#!/bin/sh
printf started >"${0%/*}/inspecting"
exec /bin/sleep 10
`), 0700); err != nil {
		t.Fatal(err)
	}
	debug, err := newFailureShell("/bin/sh", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer debug.close()

	ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel()
	wrapper := strings.ReplaceAll(retentionWrapper, failureMarker, `"$0"`)
	command := exec.CommandContext(ctx, debug.shell, "-c", wrapper, debug.path, "/bin/sh", "-c",
		"while [ ! -e inspecting ]; do /bin/sleep 0.01; done")
	command.Dir, command.Stdin = root, debug.input
	backend := &Backend{attach: server, keepAttachedShell: true}
	identity := engine.JobIdentity{RunID: "run", JobID: "image", Attempt: 1}
	err = backend.runAttachable(ctx, command, runtimePath, nil, "container", "/workspace", identity, new(atomic.Bool), debug, nil)
	if err != nil || ctx.Err() != nil {
		t.Fatalf("job completion waited for the runtime startup probe: %v, context %v", err, ctx.Err())
	}
}

func TestRuntimeStartFailureIsDistinguishedFromCommandExit(t *testing.T) {
	root, err := os.MkdirTemp(".", "attach-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	server, err := liveattach.NewServer(filepath.Join(root, "ipc"))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for _, test := range []struct {
		name    string
		code    int
		fails   bool
		wrapped bool
		want    engine.JobResult
	}{
		{name: "runtime 125", code: 125, fails: true, wrapped: true, want: engine.JobResult{FailureKind: workflow.FailureRunnerSystem}},
		{name: "runtime 126", code: 126, fails: true, wrapped: true, want: engine.JobResult{FailureKind: workflow.FailureRunnerSystem}},
		{name: "runtime 127", code: 127, fails: true, wrapped: true, want: engine.JobResult{FailureKind: workflow.FailureRunnerSystem}},
		{name: "entrypoint", code: 1, fails: true, wrapped: true, want: engine.JobResult{ExitCode: 1}},
		{name: "command 125", code: 125, wrapped: true, want: engine.JobResult{ExitCode: 125}},
		{name: "command 127", code: 127, wrapped: true, want: engine.JobResult{ExitCode: 127}},
		{name: "runtime without wrapper", code: 125, fails: true, want: engine.JobResult{ExitCode: 125}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtimePath := filepath.Join(t.TempDir(), "runtime")
			script := fmt.Sprintf(`#!/bin/sh
[ "$1" = run ] || exit 0
if [ %[1]t = true ]; then echo 'cannot start container' >&2; exit %[3]d; fi
for arg do
  case "$arg" in *,target=%[2]s) marker=${arg#type=bind,source=}; marker=${marker%%,target=*} ;; esac
done
while [ "$1" != --entrypoint ]; do shift; done
shell=$2
shift 4
command=$(printf '%%s' "$1" | /bin/sed "s|%[2]s|$marker|")
shift
exec "$shell" -c "$command" "$@"
`, test.fails, failureMarker, test.code)
			if err := os.WriteFile(runtimePath, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			options := Options{Workspace: t.TempDir(), Runtime: runtimePath, SecurityOptions: []string{"label=disable"}}
			if test.wrapped {
				options.Attach, options.KeepAttachedShell = server, true
			}
			backend, err := New(&localBackend{}, options)
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			result, err := backend.Execute(t.Context(), engine.JobInvocation{
				Identity: engine.JobIdentity{RunID: "run", JobID: "image", Attempt: 1},
				Job:      workflow.Job{ID: "image", Action: workflow.Command{Image: "fixture", Path: "/bin/sh", Args: []string{"-c", fmt.Sprintf("exit %d", test.code)}}},
			}, engine.JobOutput{Stderr: &output})
			if err != nil || result.ExitCode != test.want.ExitCode || result.FailureKind != test.want.FailureKind {
				t.Fatalf("result = %+v, %v, want %+v", result, err, test.want)
			}
			reported := strings.Contains(output.String(), fmt.Sprintf(`start job container from image "fixture": exit status %d`, test.code))
			if reported != (test.want.FailureKind != "") {
				t.Fatalf("job output = %q", output.String())
			}
		})
	}
}

func TestAttachShellBoundsHungProbe(t *testing.T) {
	root, err := os.MkdirTemp(".", "attach-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, _ = filepath.Abs(root)
	runtimePath := filepath.Join(root, "runtime")
	if err := os.WriteFile(runtimePath, []byte("#!/bin/sh\nexec /bin/sleep 50\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	start := time.Now()
	err = attachShell(ctx, runtimePath, nil, "container", "/workspace", "/bin/bash", nil, nil, nil)
	if !errors.Is(err, liveattach.ErrShellStart) || time.Since(start) > 5*time.Second || ctx.Err() != nil {
		t.Fatalf("hung probe was not independently bounded: %v, elapsed %v, parent %v", err, time.Since(start), ctx.Err())
	}
}

func TestAttachShellProbesRequestedExecutableWithoutSh(t *testing.T) {
	root, err := os.MkdirTemp(".", "attach-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, _ = filepath.Abs(root)
	runtimePath := filepath.Join(root, "runtime")
	script := `#!/bin/sh
case "$1" in
inspect) echo true ;;
exec)
  if [ "$2" = container ]; then
    if [ "$3" != /bin/bash ] || [ "$4" != -c ] || [ "$5" != "exit 0" ]; then
      echo "$SECRET" >&2
      exit 1
    fi
  else
    printf 'alternate-shell-ready\n'
  fi
  ;;
esac
`
	if err := os.WriteFile(runtimePath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var output bytes.Buffer
	environment := []string{"SECRET=never-expose-this"}
	if err := attachShell(ctx, runtimePath, environment, "container", "/workspace", "/bin/bash", nil, &output, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "alternate-shell-ready") {
		t.Fatalf("requested shell did not start: %q", output.String())
	}
	output.Reset()
	err = attachShell(ctx, runtimePath, environment, "container", "/workspace", "/bin/missing", nil, &output, nil)
	if !errors.Is(err, liveattach.ErrShellStart) || strings.Contains(err.Error(), "never-expose-this") || output.Len() != 0 {
		t.Fatalf("probe error/output leaked runtime environment: %v %q", err, output.String())
	}
}
