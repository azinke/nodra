package oci

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

type localBackend struct {
	checked  int
	executed int
}

func (backend *localBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	backend.checked++
	return nil, nil
}

func (backend *localBackend) Execute(context.Context, engine.JobInvocation, engine.JobOutput) (engine.JobResult, error) {
	backend.executed++
	return engine.JobResult{}, nil
}

func TestNoImageJobsDelegateToLocalBackend(t *testing.T) {
	local := &localBackend{}
	backend, err := New(local, Options{Workspace: t.TempDir(), Environment: map[string]string{"PATH": ""}})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{ID: "plain", Action: workflow.Command{Path: "true"}}
	if _, err := backend.Check(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{}); err != nil {
		t.Fatal(err)
	}
	if local.checked != 1 || local.executed != 1 {
		t.Fatalf("local backend calls = check:%d execute:%d", local.checked, local.executed)
	}
}

func TestImageCheckRequiresRuntimeAndWorkspaceBoundedWorkdir(t *testing.T) {
	workspace := t.TempDir()
	local := &localBackend{}
	backend, err := New(local, Options{
		Workspace: workspace, Runtime: "missing-runtime", Environment: map[string]string{"PATH": ""},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{ID: "image", Action: workflow.Command{
		Path: "sh", Image: "alpine:latest", Dir: filepath.Join(workspace, ".."),
	}}
	diagnostics, err := backend.Check(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	if len(diagnostics) != 2 || diagnostics[0].Code != "oci.command.directory" ||
		diagnostics[1].Code != "oci.runtime.missing" {
		t.Fatalf("diagnostics = %#v", diagnostics)
	}
	if local.checked != 0 {
		t.Fatalf("image job was delegated to local backend: %d checks", local.checked)
	}
}

func TestImageCheckRejectsInvalidEntrypoint(t *testing.T) {
	workspace := t.TempDir()
	fakeRuntime := filepath.Join(workspace, "runtime")
	if err := os.WriteFile(fakeRuntime, []byte(""), 0o700); err != nil {
		t.Fatal(err)
	}
	backend, err := New(&localBackend{}, Options{Workspace: workspace, Runtime: fakeRuntime})
	if err != nil {
		t.Fatal(err)
	}
	for _, entrypoint := range [][]string{{"", "arg"}, {"/wrapper", "bad\x00arg"}, {"sh", "-c", "ignored"}, {"sh", "-lc"}} {
		job := workflow.Job{ID: "image", Action: workflow.Command{Path: "sh", Image: "alpine", ImageEntrypoint: entrypoint}}
		diagnostics, err := backend.Check(context.Background(), job)
		if err != nil || len(diagnostics) != 1 || diagnostics[0].Code != "oci.image.entrypoint" {
			t.Fatalf("entrypoint %#v: diagnostics = %#v, error = %v", entrypoint, diagnostics, err)
		}
	}
}

func TestNewRequiresLocalBackend(t *testing.T) {
	if _, err := New(nil, Options{}); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("New(nil) error = %v", err)
	}
}

func TestContainerArgumentsPreserveOfflineAndSecretRedactionBoundary(t *testing.T) {
	job := workflow.Job{Action: workflow.Command{
		Path: "sh", Args: []string{"-e", "-c", "echo \"$TOKEN\""}, Image: "alpine:latest",
	}}
	got := containerArguments(job, container{
		name: "nod-run-1", runID: "run", workspace: "/work/project", directory: "/workspace",
	}, []string{"TOKEN"}, true)
	want := []string{
		"run", "--rm", "--init",
		"--name", "nod-run-1",
		"--label", "nod.run=run",
		"--mount", "type=bind,source=/work/project,target=/workspace",
		"--workdir", "/workspace",
		"--pull=never",
		"--env", "TOKEN",
		"--entrypoint", "sh", "alpine:latest",
		"-e", "-c", "echo \"$TOKEN\"",
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("container arguments = %#v, want %#v", got, want)
	}
}

func TestContainerEntrypointOverrides(t *testing.T) {
	for _, test := range []struct {
		name       string
		entrypoint []string
		want       []string
	}{
		{"reset", []string{""}, []string{"run", "--rm", "--init", "--mount", "type=bind,source=/work,target=/workspace", "--workdir", "/workspace", "--entrypoint", "", "alpine", "sh", "-e", "-c", "echo ok"}},
		{"custom", []string{"/bin/sh", "-c"}, []string{"run", "--rm", "--init", "--mount", "type=bind,source=/work,target=/workspace", "--workdir", "/workspace", "--entrypoint", "/bin/sh", "alpine", "-c", "exec 'sh' '-e' '-c' 'echo ok'"}},
		{"shell", []string{"/bin/sh"}, []string{"run", "--rm", "--init", "--mount", "type=bind,source=/work,target=/workspace", "--workdir", "/workspace", "--entrypoint", "/bin/sh", "alpine", "-c", "exec 'sh' '-e' '-c' 'echo ok'"}},
		{"wrapper", []string{"/wrapper", "--flag"}, []string{"run", "--rm", "--init", "--mount", "type=bind,source=/work,target=/workspace", "--workdir", "/workspace", "--entrypoint", "/wrapper", "alpine", "--flag", "sh", "-e", "-c", "echo ok"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			job := workflow.Job{Action: workflow.Command{Image: "alpine", ImageEntrypoint: test.entrypoint, Path: "sh", Args: []string{"-e", "-c", "echo ok"}}}
			got := containerArguments(job, container{workspace: "/work", directory: "/workspace"}, nil, false)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("arguments = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestImageExecutionRunsEntrypointCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	fakeRuntime := filepath.Join(t.TempDir(), "fake-runtime")
	script := `#!/bin/sh
[ "$1" = run ] || exit 0
while [ "$1" != "--entrypoint" ]; do shift; done
shift
case "$1" in
  /bin/sh) shift 2; exec /bin/sh "$@" ;;
  /usr/bin/env) shift 2; exec /usr/bin/env "$@" ;;
  *) exit 90 ;;
esac
`
	if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	backend, err := New(&localBackend{}, Options{Workspace: t.TempDir(), Runtime: fakeRuntime, Environment: map[string]string{"PATH": ""}})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		entrypoint []string
		path       string
		args       []string
		output     string
		exitCode   int
	}{
		{[]string{"/bin/sh", "-c"}, "/bin/sh", []string{"-e", "-c", "printf '%s\\n' \"it's working\"; exit 7"}, "it's working\n", 7},
		{[]string{"/bin/sh"}, "/bin/sh", []string{"-e", "-c", "printf '%s\\n' \"it's working\"; exit 7"}, "it's working\n", 7},
		{[]string{"/usr/bin/env"}, "/bin/echo", []string{"hello", "world"}, "hello world\n", 0},
		{[]string{"/bin/sh", "-c"}, "/bin/echo", []string{"hello", "world"}, "hello world\n", 0},
	} {
		job := workflow.Job{ID: "image", Action: workflow.Command{
			Image: "alpine", ImageEntrypoint: test.entrypoint, Path: test.path, Args: test.args,
		}}
		var output bytes.Buffer
		result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{Stdout: &output})
		if err != nil || result.ExitCode != test.exitCode || output.String() != test.output {
			t.Fatalf("entrypoint %#v: result = %#v, output = %q, error = %v", test.entrypoint, result, output.String(), err)
		}
	}
}

func TestImageExecutionClassifiesActionTimeoutWithoutContainerRuntime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	workspace := t.TempDir()
	fakeRuntime := filepath.Join(workspace, "fake-runtime")
	if err := os.WriteFile(fakeRuntime, []byte("#!/bin/sh\n[ \"$1\" = run ] && exec /bin/sleep 10\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	local := &localBackend{}
	backend, err := New(local, Options{
		Workspace: workspace, Runtime: fakeRuntime, Environment: map[string]string{"PATH": ""},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{ID: "image", Action: workflow.Command{
		Path: "sh", Image: "alpine:latest", Timeout: 100 * time.Millisecond,
	}}
	result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{})
	if err != nil || result.ExitCode != timeoutExitCode || result.FailureKind != workflow.FailureJobTimeout {
		t.Fatalf("OCI timeout = %+v, %v", result, err)
	}
}

func TestImageExecutionMountsAttemptWorkspaceAndBindsPlaceholder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	source, attempt := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(attempt, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(t.TempDir(), "arguments")
	fakeRuntime := filepath.Join(t.TempDir(), "fake-runtime")
	script := "#!/bin/sh\n[ \"$1\" = run ] && printf '%s\\n' \"$@\" > " + record + "\nexit 0\n"
	if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	backend, err := New(&localBackend{}, Options{Workspace: source, Runtime: fakeRuntime, Environment: map[string]string{"PATH": ""}})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{ID: "image", Action: workflow.Command{
		Path: "sh", Image: "alpine:latest", Dir: workflow.WorkspacePlaceholder + "/sub",
		Args: []string{"-c", "ls " + workflow.WorkspacePlaceholder},
	}}
	invocation := engine.JobInvocation{Job: job, Workspace: attempt, Identity: engine.JobIdentity{RunID: "run-1", JobID: "image", Attempt: 1}}
	if result, err := backend.Execute(context.Background(), invocation, engine.JobOutput{}); err != nil || result.ExitCode != 0 {
		t.Fatalf("execute = %+v, %v", result, err)
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	arguments := string(data)
	for _, want := range []string{
		"type=bind,source=" + attempt + ",target=/workspace\n", "--workdir\n/workspace/sub\n",
		"nod.run=run-1\n", "ls /workspace\n",
	} {
		if !strings.Contains(arguments, want) {
			t.Fatalf("arguments %q do not contain %q", arguments, want)
		}
	}
	if strings.Contains(arguments, source) {
		t.Fatalf("source workspace %s leaked into an isolated container: %q", source, arguments)
	}
}

func TestUnconfirmedContainerRemovalReportsBusyWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	for name, test := range map[string]struct {
		rm   string
		busy bool
	}{
		"auto-removed": {rm: "echo 'Error: No such container: x' >&2; exit 1", busy: false},
		"removed":      {rm: "exit 0", busy: false},
		"daemon down":  {rm: "echo 'Cannot connect to the daemon' >&2; exit 1", busy: true},
	} {
		fakeRuntime := filepath.Join(t.TempDir(), "fake-runtime")
		script := "#!/bin/sh\nif [ \"$1\" = rm ]; then " + test.rm + "; fi\nexit 0\n"
		if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		backend, err := New(&localBackend{}, Options{Workspace: t.TempDir(), Runtime: fakeRuntime, Environment: map[string]string{"PATH": ""}})
		if err != nil {
			t.Fatal(err)
		}
		invocation := engine.JobInvocation{
			Job:       workflow.Job{ID: "image", Action: workflow.Command{Path: "true", Image: "alpine:latest"}},
			Workspace: t.TempDir(), Identity: engine.JobIdentity{RunID: "run-1", JobID: "image", Attempt: 1},
		}
		_, err = backend.Execute(context.Background(), invocation, engine.JobOutput{})
		if errors.Is(err, engine.ErrWorkspaceBusy) != test.busy || !test.busy && err != nil {
			t.Fatalf("%s: execute error = %v, want busy %v", name, err, test.busy)
		}
	}
}
