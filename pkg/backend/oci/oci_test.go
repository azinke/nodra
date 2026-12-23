package oci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/secretfiles"
	"github.com/azinke/nodra/pkg/workflow"
)

// TestMain pins SELinux detection off so argument assertions do not depend
// on the host.
func TestMain(m *testing.M) {
	if handled, code := handleRegistryTestRuntime(); handled {
		os.Exit(code)
	}
	if handled, code := HandleServiceProbe(os.Args[1:]); handled {
		os.Exit(code)
	}
	selinuxEnabled = func() bool { return false }
	os.Exit(m.Run())
}

func TestSELinuxRelabelsWorkspaceAndAppliesSecurityOptions(t *testing.T) {
	selinuxEnabled = func() bool { return true }
	defer func() { selinuxEnabled = func() bool { return false } }()
	job := workflow.Job{Action: workflow.Command{Path: "true", Image: "alpine"}}
	target := container{workspace: "/work", directory: "/workspace"}

	backend, err := New(&localBackend{}, Options{Workspace: t.TempDir(), SecurityOptions: []string{"seccomp=unconfined"}})
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(backend.containerArguments(job, target, nil), "\n")
	if !strings.Contains(args, "--volume\n/work:/workspace:z\n") || strings.Contains(args, "--mount") ||
		!strings.Contains(args, "--security-opt\nseccomp=unconfined\n") {
		t.Fatalf("relabeled arguments = %q", args)
	}
	if got := backend.workspaceMount("/a:b"); !reflect.DeepEqual(got, []string{"--mount", "type=bind,source=/a:b,target=/workspace"}) {
		t.Fatalf("colon source mount = %q", got)
	}

	disabled, err := New(&localBackend{}, Options{Workspace: t.TempDir(), SecurityOptions: []string{"label=disable"}})
	if err != nil {
		t.Fatal(err)
	}
	args = strings.Join(disabled.containerArguments(job, target, nil), "\n")
	if strings.Contains(args, ":z") || !strings.Contains(args, "--security-opt\nlabel=disable\n") {
		t.Fatalf("label-disabled arguments = %q", args)
	}

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	refused, err := New(&localBackend{}, Options{Workspace: home})
	if err != nil {
		t.Fatal(err)
	}
	_, err = refused.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{})
	if !errors.Is(err, engine.ErrExecutionNotStarted) || !strings.Contains(err.Error(), "label=disable") {
		t.Fatalf("relabeling home = %v", err)
	}

	for _, option := range []string{"", " label=disable", "--privileged", "a\nb"} {
		if _, err := New(&localBackend{}, Options{SecurityOptions: []string{option}}); err == nil {
			t.Errorf("security option %q accepted", option)
		}
	}
}

func TestExecuteMountsFileSecretsReadOnlyIntoTheJob(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	dir := t.TempDir()
	trace := filepath.Join(dir, "calls")
	fakeRuntime := filepath.Join(dir, "runtime")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" >> %q\n", trace)
	if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	value, err := secret.NewValue([]byte("private-token"))
	if err != nil {
		t.Fatal(err)
	}
	files, err := secretfiles.New(map[string]secret.Value{"TOKEN": value}, []string{"TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()

	backend, err := New(&localBackend{}, Options{
		Workspace: dir, Runtime: fakeRuntime, RequireImage: true, Environment: map[string]string{"PATH": "/bin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{
		ID: "file-secret", SecretFiles: []string{"TOKEN"},
		Action: workflow.Command{Path: "sh", Image: "alpine"},
	}
	invocation := engine.JobInvocation{Job: job, SecretFilePaths: files.Paths()}
	for i := 0; i < 2; i++ {
		if _, err := backend.Execute(context.Background(), invocation, engine.JobOutput{}); err != nil {
			t.Fatal(err)
		}
	}
	args, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	text := string(args)
	if !strings.Contains(text, "--mount\ntype=bind,source="+files.Paths()["TOKEN"]+",target=/nod-secret-") ||
		!strings.Contains(text, ",readonly\n") || !strings.Contains(text, "--env\nTOKEN=/nod-secret-") ||
		strings.Contains(text, "private-token") {
		t.Fatalf("file secret was not privately mounted for the job: %s", text)
	}
}

func TestExecuteRejectsSecretMountPathWithComma(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("secret file permissions are unsupported on Windows")
	}
	dir := t.TempDir()
	secretDir := filepath.Join(dir, "with,comma")
	if err := os.Mkdir(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(secretDir, "TOKEN")
	if err := os.WriteFile(secretPath, []byte("private-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeRuntime := filepath.Join(dir, "runtime")
	trace := filepath.Join(dir, "calls")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" >> %q\n", trace)
	if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	backend, err := New(&localBackend{}, Options{
		Workspace: dir, Runtime: fakeRuntime, RequireImage: true, Environment: map[string]string{"PATH": "/bin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{
		ID: "file-secret", SecretFiles: []string{"TOKEN"},
		Action: workflow.Command{Path: "sh", Image: "alpine"},
	}
	_, err = backend.Execute(context.Background(), engine.JobInvocation{
		Job: job, SecretFilePaths: map[string]string{"TOKEN": secretPath},
	}, engine.JobOutput{})
	if err == nil || !strings.Contains(err.Error(), "comma") {
		t.Fatalf("comma-containing mount path error = %v", err)
	}
	if _, err := os.Stat(trace); !os.IsNotExist(err) {
		t.Fatalf("OCI runtime started before path validation: %v", err)
	}
}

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
	if backend.NeedsWritableWorkspace(job) {
		t.Fatal("local fallback requires container workspace permissions")
	}
	job.Action.Image = "alpine"
	if !backend.NeedsWritableWorkspace(job) {
		t.Fatal("image job did not request container workspace permissions")
	}
	defaultImage, err := New(local, Options{Workspace: t.TempDir(), RequireImage: true, DefaultImage: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	job.Action.Image = ""
	if !defaultImage.NeedsWritableWorkspace(job) {
		t.Fatal("default image did not request container workspace permissions")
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

func TestExplicitRunnerRejectsRelativeRuntimePath(t *testing.T) {
	if _, err := New(&localBackend{}, Options{RequireImage: true, Runtime: "./bin/podman"}); err == nil {
		t.Fatal("accepted a relative runtime path")
	}
}

func TestContainerArgumentsPreserveOfflineAndSecretRedactionBoundary(t *testing.T) {
	job := workflow.Job{Action: workflow.Command{
		Path: "sh", Args: []string{"-e", "-c", "echo \"$TOKEN\""}, Image: "alpine:latest",
	}}
	got := (&Backend{offline: true}).containerArguments(job, container{
		name: "nod-run-1", runID: "run", workspace: "/work/project", directory: "/workspace",
	}, []string{"TOKEN"})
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

func TestExplicitRunnerOptionsApplyOnlyToJobAndBoundServices(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	fakeRuntime := filepath.Join(dir, "runtime")
	script := `#!/bin/sh
	printf '%s\n' '---' "$@" >> "$TRACE"
	if [ "$1" = inspect ]; then printf '[{}]\n'; fi
	`
	if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	backend, err := New(&localBackend{}, Options{
		Workspace: dir, Runtime: fakeRuntime, Environment: map[string]string{"TRACE": log},
		RequireImage: true, DefaultImage: "alpine:3", Platform: "linux/arm64", Privileged: true,
		Mounts:        []Mount{{Source: "/opt/tools", Target: "/tools", ReadOnly: true}},
		Devices:       []Device{{Source: "/dev/example", Target: "/dev/example", Permissions: "rw"}},
		Limits:        Limits{MilliCPU: 1500, MemoryBytes: 2 << 30},
		ServiceLimits: Limits{MilliCPU: 500, MemoryBytes: 256 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{
		ID: "job", Action: workflow.Command{Path: "sh"},
		Services: []workflow.Service{{Image: "redis:7", Aliases: []string{"redis"}}},
	}
	if diagnostics, err := backend.Check(context.Background(), job); err != nil || len(diagnostics) != 0 {
		t.Fatalf("check: %#v %v", diagnostics, err)
	}
	result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("execute: %#v %v", result, err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var jobCall, serviceCall string
	for _, call := range strings.Split(string(data), "---\n") {
		if strings.HasPrefix(call, "run\n--detach\n") {
			serviceCall = call
		} else if strings.HasPrefix(call, "run\n--rm\n--init\n") {
			jobCall = call
		}
	}
	for _, expected := range []string{
		"--platform\nlinux/arm64\n", "--privileged\n", "--cpus\n1.5\n",
		"--memory\n2147483648\n", "type=bind,source=/opt/tools,target=/tools,readonly\n",
		"--device\n/dev/example:/dev/example:rw\n", "alpine:3\n",
	} {
		if !strings.Contains(jobCall, expected) {
			t.Errorf("job call missing %q:\n%s", expected, jobCall)
		}
	}
	for _, expected := range []string{"--platform\nlinux/arm64\n", "--cpus\n0.5\n", "--memory\n268435456\n"} {
		if !strings.Contains(serviceCall, expected) {
			t.Errorf("service call missing %q:\n%s", expected, serviceCall)
		}
	}
	for _, forbidden := range []string{"--privileged\n", "--device\n", "source=/opt/tools"} {
		if strings.Contains(serviceCall, forbidden) {
			t.Errorf("service inherited %q:\n%s", forbidden, serviceCall)
		}
	}
}

func TestOCICleanupUsesPlatformAndResourceLimits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	dir := t.TempDir()
	workspace := filepath.Join(dir, "workspace")
	blocked := filepath.Join(workspace, "blocked")
	if err := os.MkdirAll(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(blocked, 0o700)
	if !foreignOwned(workspace) {
		t.Skip("cannot simulate a workspace requiring ownership restoration")
	}
	trace := filepath.Join(dir, "calls")
	runtimePath := filepath.Join(dir, "runtime")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '---' \"$@\" >> %q\n", trace)
	if err := os.WriteFile(runtimePath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	backend, err := New(&localBackend{}, Options{
		Workspace: workspace, Runtime: runtimePath, RequireImage: true, Platform: "linux/arm64",
		Privileged: true, Limits: Limits{MilliCPU: 500, MemoryBytes: 64 << 20},
		Devices: []Device{{Source: "/dev/example", Target: "/dev/example", Permissions: "rw"}},
		Mounts:  []Mount{{Source: "/opt/tools", Target: "/tools"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.cleanup(runtimePath, "container", workflow.Command{Image: "image"}, workspace, true, nil, serviceResources{}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(string(data), "---\n")
	if len(calls) != 3 || !strings.Contains(calls[2], "--platform\nlinux/arm64\n") ||
		!strings.Contains(calls[2], "--cpus\n0.5\n--memory\n67108864\n") ||
		strings.Contains(calls[2], "--privileged") || strings.Contains(calls[2], "--device") ||
		strings.Contains(calls[2], "target=/tools") {
		t.Fatalf("unsafe or unbounded ownership cleanup: %s", data)
	}
}

func TestExplicitRunnerRecordsPrivateRuntimeContext(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	dir := t.TempDir()
	trace := filepath.Join(dir, "calls")
	fakeRuntime := filepath.Join(dir, "runtime")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s|%%s|%%s\n' "$1" "$HOME" "$XDG_RUNTIME_DIR" >> %q
if [ "$1" = run ]; then printf 'arg:%%s\n' "$@" >> %q; fi
`, trace, trace)
	if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	resolvedRuntime, err := filepath.EvalSymlinks(fakeRuntime)
	if err != nil {
		t.Fatal(err)
	}
	client := map[string]string{"HOME": filepath.Join(dir, "home"), "XDG_RUNTIME_DIR": filepath.Join(dir, "run")}
	backend, err := New(&localBackend{}, Options{
		Workspace: dir, Runtime: fakeRuntime, RequireImage: true,
		Environment: map[string]string{"PATH": "/bin"}, RuntimeEnvironment: client,
	})
	if err != nil {
		t.Fatal(err)
	}
	token, err := secret.NewValue([]byte("private-token"))
	if err != nil {
		t.Fatal(err)
	}
	var recorded engine.ContainerRuntime
	_, err = backend.Execute(context.Background(), engine.JobInvocation{
		Job:     workflow.Job{ID: "job", Action: workflow.Command{Path: "sh", Image: "alpine"}},
		Secrets: map[string]secret.Value{"TOKEN": token},
		RecordContainerRuntime: func(runtime engine.ContainerRuntime) error {
			recorded = runtime
			return nil
		},
	}, engine.JobOutput{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"HOME": client["HOME"], "XDG_RUNTIME_DIR": client["XDG_RUNTIME_DIR"], "PATH": "/bin"}
	if recorded.Path != resolvedRuntime || recorded.ContextUnknown || !reflect.DeepEqual(recorded.Environment, want) {
		t.Fatalf("recorded runtime = %#v", recorded)
	}
	cleanup, err := New(&localBackend{}, Options{
		Workspace: dir, Runtime: recorded.Path, RuntimeEnvironment: recorded.Environment,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanup.RemoveRunContainers(context.Background(), []string{"run"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "run|"+client["HOME"]+"|"+client["XDG_RUNTIME_DIR"]) ||
		!strings.Contains(text, "ps|"+client["HOME"]+"|"+client["XDG_RUNTIME_DIR"]) ||
		strings.Contains(text, "arg:HOME\n") || strings.Contains(text, "private-token") {
		t.Fatalf("runtime context or environment leaked: %s", text)
	}
	if _, err := New(&localBackend{}, Options{RuntimeEnvironment: map[string]string{"DOCKER_AUTH_CONFIG": "secret"}}); err == nil {
		t.Fatal("accepted a secret runtime context variable")
	}
}

func TestLegacyRuntimeControlContextIsNotRecorded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	dir := t.TempDir()
	fakeRuntime := filepath.Join(dir, "runtime")
	if err := os.WriteFile(fakeRuntime, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	backend, err := New(&localBackend{}, Options{
		Workspace: dir, Runtime: fakeRuntime, Environment: map[string]string{"PATH": "/bin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	value, err := secret.NewValue([]byte("private-value"))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		unknown bool
	}{{"DOCKER_HOST", true}, {"HOME", true}, {"TOKEN", false}} {
		var recorded engine.ContainerRuntime
		_, err = backend.Execute(context.Background(), engine.JobInvocation{
			Job: workflow.Job{ID: "job", Action: workflow.Command{
				Path: "sh", Image: "alpine", Env: map[string]string{"CI_JOB_NAME": "job"},
			}},
			Secrets: map[string]secret.Value{test.name: value},
			RecordContainerRuntime: func(runtime engine.ContainerRuntime) error {
				recorded = runtime
				return nil
			},
		}, engine.JobOutput{})
		if err != nil {
			t.Fatal(err)
		}
		if recorded.ContextUnknown != test.unknown || len(recorded.Environment) != 1 || recorded.Environment["PATH"] != "/bin" {
			t.Fatalf("%s: recorded runtime context = %#v", test.name, recorded)
		}
	}
}

func TestExplicitRunnerRequiresImageAndProtectsRuntimeSecrets(t *testing.T) {
	dir := t.TempDir()
	fakeRuntime := filepath.Join(dir, "runtime")
	if err := os.WriteFile(fakeRuntime, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	backend, err := New(&localBackend{}, Options{Workspace: dir, Runtime: fakeRuntime, RequireImage: true})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{ID: "job", Action: workflow.Command{Path: "sh"}}
	diagnostics, err := backend.Check(context.Background(), job)
	if err != nil || len(diagnostics) != 1 || diagnostics[0].Code != "oci.image.required" {
		t.Fatalf("missing image: %#v %v", diagnostics, err)
	}
	job.Action.Image = "alpine"
	job.Action.Env = map[string]string{"DOCKER_HOST": "tcp://example.test"}
	diagnostics, err = backend.Check(context.Background(), job)
	if err != nil || len(diagnostics) != 0 {
		t.Fatalf("container runtime variable: %#v %v", diagnostics, err)
	}
	job.Action.Env = nil
	token, err := secret.NewValue([]byte("private-daemon"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = backend.Execute(context.Background(), engine.JobInvocation{
		Job: job, Secrets: map[string]secret.Value{"DOCKER_HOST": token},
	}, engine.JobOutput{})
	if !errors.Is(err, engine.ErrExecutionNotStarted) {
		t.Fatalf("pre-launch rejection did not report that execution never started: %v", err)
	}
}

func TestExplicitRunnerSeparatesContainerAndRuntimeEnvironments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	for _, hostCache := range []bool{false, true} {
		t.Run(fmt.Sprintf("host-cache=%t", hostCache), func(t *testing.T) {
			dir := t.TempDir()
			trace := filepath.Join(dir, "calls")
			fakeRuntime := filepath.Join(dir, "runtime")
			script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' '---' >> %q
printf 'client:%%s|%%s|%%s|%%s|%%s\n' "${HOME-unset}" "${XDG_CACHE_HOME-unset}" "${DOCKER_HOST-unset}" "${JOB_ONLY-unset}" "${TOKEN:+present}" >> %q
printf 'arg:%%s\n' "$@" >> %q
if [ "$1" = inspect ]; then printf '[{}]\n'; fi
`, trace, trace, trace)
			if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			client := map[string]string{"HOME": "/host/home"}
			cache := "unset"
			if hostCache {
				client["XDG_CACHE_HOME"] = "/host/cache"
				cache = "/host/cache"
			}
			backend, err := New(&localBackend{}, Options{
				Workspace: dir, Runtime: fakeRuntime, RequireImage: true,
				Environment: map[string]string{"PATH": "/bin"}, RuntimeEnvironment: client,
			})
			if err != nil {
				t.Fatal(err)
			}
			token, err := secret.NewValue([]byte("private-token"))
			if err != nil {
				t.Fatal(err)
			}
			job := workflow.Job{
				ID: "job",
				Action: workflow.Command{Path: "sh", Image: "client", Env: map[string]string{
					"HOME": "/container/home", "XDG_CACHE_HOME": "/container/cache",
					"DOCKER_HOST": "job-host", "JOB_ONLY": "job-value", "EMPTY": "",
				}},
				Services: []workflow.Service{{
					Image: "service", PullPolicy: []string{"always"},
					Variables: map[string]string{"XDG_CACHE_HOME": "/service/cache", "DOCKER_HOST": "service-host"},
				}},
			}
			if diagnostics, err := backend.Check(context.Background(), job); err != nil || len(diagnostics) != 0 {
				t.Fatalf("check: %#v %v", diagnostics, err)
			}
			var recorded engine.ContainerRuntime
			_, err = backend.Execute(context.Background(), engine.JobInvocation{
				Job: job, Secrets: map[string]secret.Value{"TOKEN": token},
				RecordContainerRuntime: func(value engine.ContainerRuntime) error {
					recorded = value
					return nil
				},
			}, engine.JobOutput{})
			if err != nil {
				t.Fatal(err)
			}
			if recorded.ContextUnknown || recorded.Environment["HOME"] != "/host/home" ||
				recorded.Environment["DOCKER_HOST"] != "" || recorded.Environment["XDG_CACHE_HOME"] != client["XDG_CACHE_HOME"] {
				t.Fatalf("recorded runtime context = %#v", recorded)
			}
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			var jobCall, serviceCall string
			for _, call := range strings.Split(string(data), "---\n") {
				if call == "" {
					continue
				}
				if !strings.HasPrefix(call, "client:/host/home|"+cache+"|unset|unset|") {
					t.Errorf("job variables reached runtime: %s", call)
				}
				if strings.Contains(call, "arg:run\narg:--detach\n") {
					serviceCall = call
				}
				if strings.Contains(call, "arg:run\narg:--rm\narg:--init\n") {
					jobCall = call
				}
			}
			for _, expected := range []string{
				"arg:HOME=/container/home\n", "arg:XDG_CACHE_HOME=/container/cache\n",
				"arg:DOCKER_HOST=job-host\n", "arg:JOB_ONLY=job-value\n", "arg:EMPTY=\n",
				"arg:--env\narg:TOKEN\n",
			} {
				if !strings.Contains(jobCall, expected) {
					t.Errorf("job call missing %q:\n%s", expected, jobCall)
				}
			}
			for _, expected := range []string{"arg:HOME=/container/home\n", "arg:XDG_CACHE_HOME=/service/cache\n", "arg:DOCKER_HOST=service-host\n"} {
				if !strings.Contains(serviceCall, expected) {
					t.Errorf("service call missing %q:\n%s", expected, serviceCall)
				}
			}
			if strings.Contains(serviceCall, "arg:TOKEN") || strings.Contains(string(data), "private-token") ||
				!strings.Contains(serviceCall, "|unset|unset|\n") {
				t.Fatalf("secret reached arguments or service: %s", data)
			}
			_, err = backend.Execute(context.Background(), engine.JobInvocation{
				Job: job,
				RecordContainerRuntime: func(value engine.ContainerRuntime) error {
					recorded = value
					return nil
				},
			}, engine.JobOutput{})
			if err != nil || recorded.ContextUnknown {
				t.Fatalf("job variables changed runtime context: %#v, %v", recorded, err)
			}
		})
	}
}

func TestExplicitRunnerRejectsInvalidRuntimeOptions(t *testing.T) {
	for _, options := range []Options{
		{Platform: "linux/arm64"},
		{RequireImage: true, Platform: "arm64"},
		{RequireImage: true, Mounts: []Mount{{Source: "relative", Target: "/tools"}}},
		{RequireImage: true, Mounts: []Mount{{Source: "/tools", Target: "/workspace"}}},
		{RequireImage: true, Devices: []Device{{Source: "/dev/test", Target: "/dev/test", Permissions: "rr"}}},
		{RequireImage: true, Limits: Limits{MilliCPU: -1}},
	} {
		if _, err := New(&localBackend{}, options); err == nil {
			t.Errorf("accepted invalid options: %#v", options)
		}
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
			got := (&Backend{}).containerArguments(job, container{workspace: "/work", directory: "/workspace"}, nil)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("arguments = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestRetentionReusesOCICommandShell(t *testing.T) {
	backend := &Backend{keepAttachedShell: true}
	for _, test := range []struct {
		command workflow.Command
		want    string
	}{
		{workflow.Command{Path: "/bin/bash"}, "/bin/bash"},
		{workflow.Command{Path: "sh", ImageEntrypoint: []string{""}}, "sh"},
		{workflow.Command{Path: "sh", ImageEntrypoint: []string{"/bin/dash", "-c"}}, "/bin/dash"},
		{workflow.Command{Path: "/app/program"}, ""},
		{workflow.Command{Path: "sh", ImageEntrypoint: []string{"/app/entrypoint"}}, ""},
	} {
		if got := backend.wrapperShell(test.command); got != test.want {
			t.Errorf("wrapper for %q with entrypoint %q = %q, want %q", test.command.Path, test.command.ImageEntrypoint, got, test.want)
		}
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
		Args: []string{"-c", "ls " + workflow.WorkspacePlaceholder + " " + workflow.WorkspaceParentPlaceholder},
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
		"nod.run=run-1\n", "ls /workspace /\n",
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

func serviceTestBackend(t *testing.T, mode string) (*Backend, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	dir := t.TempDir()
	trace := filepath.Join(dir, "trace")
	fakeRuntime := filepath.Join(dir, "runtime")
	script := fmt.Sprintf(`#!/bin/sh
	trace=%q
	mode=%q
	printf 'call' >> "$trace"
	for arg do printf ' <%%s>' "$arg" >> "$trace"; done
	printf '\n' >> "$trace"
	if [ "$mode" = require-env ] && [ "${CONTEXT_MARKER-unset}" != from-job ]; then exit 8; fi
	if [ "$1" = inspect ]; then
	  [ "$mode" = inspect-fail ] && exit 7
	  [ "$mode" = readiness-timeout ] && exec /bin/sleep 10
	  shift
	  printf '['
	  separator=''
	  for arg do printf '%%s{}' "$separator"; separator=','; done
	  printf ']\n'
	fi
	if [ "$1" = image ] && [ "$2" = inspect ]; then printf '[{"Config":{"Cmd":["image-command","image-argument"]}}]\n'; fi
	if [ "$1" = pull ] && [ "$mode" = pull-fail ]; then exit 9; fi
	if [ "$1" = network ] && [ "$2" = create ]; then printf '%%s\n' "$arg" > "$trace.network"; fi
	if [ "$1" = network ] && [ "$2" = create ] && [ "$mode" = network-fail ]; then
	  exit 3
	fi
	if [ "$1" = run ] && [ "$2" = --detach ]; then
	  printf '%%s\n' "$4" > "$trace.service"
	  printf 'service-env:%%s|%%s|%%s\n' "${POSTGRES_PASSWORD-unset}" "${DB_ROLE-unset}" "${PRIVATE_TOKEN-unset}" >> "$trace"
	  case "$mode" in
	    start-fail) exit 4 ;;
	    second-fail)
	      if [ -f "$trace.first" ]; then exit 6; fi
	      printf 'started\n' > "$trace.first" ;;
	    timeout|timeout-remove-fail) exec /bin/sleep 10 ;;
	  esac
	fi
	if [ "$1" = run ] && [ "$2" = --rm ]; then
	  printf 'job-env:%%s\n' "${PRIVATE_TOKEN-unset}" >> "$trace"
	fi
	if [ "$1" = rm ] && { [ "$mode" = remove-fail ] || [ "$mode" = timeout-remove-fail ]; } && [ -f "$trace.service" ]; then
	  IFS= read -r service < "$trace.service"
	  [ "$4" = "$service" ] && exit 5
	fi
	exit 0
	`, trace, mode)
	if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	backend, err := New(&localBackend{}, Options{
		Workspace: t.TempDir(), Runtime: fakeRuntime, Environment: map[string]string{"PATH": "/usr/bin:/bin"}, Offline: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return backend, trace
}

func serviceCalls(t *testing.T, trace string) ([][]string, string) {
	t.Helper()
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "call <") {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(line, "call <"), "> <")
		parts[len(parts)-1] = strings.TrimSuffix(parts[len(parts)-1], ">")
		calls = append(calls, parts)
	}
	return calls, string(data)
}

func optionValue(args []string, name string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == name {
			return args[i+1]
		}
	}
	return ""
}

func TestServiceExecutionSharesNetworkAndCleansUp(t *testing.T) {
	backend, trace := serviceTestBackend(t, "")
	token, err := secret.NewValue([]byte("only-for-job"))
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	job := workflow.Job{
		ID: "job",
		Action: workflow.Command{Image: "client", Path: "sh", Env: map[string]string{
			"POSTGRES_PASSWORD": "from-job", "DB_ROLE": "job",
		}},
		Services: []workflow.Service{{
			Image: "postgres:16-alpine", Aliases: []string{"postgres", "database"},
			Variables: map[string]string{"DB_ROLE": "service"},
		}},
	}
	result, err := backend.Execute(context.Background(), engine.JobInvocation{
		Job: job, Workspace: workspace, Identity: engine.JobIdentity{RunID: "run-1"},
		Secrets: map[string]secret.Value{"PRIVATE_TOKEN": token},
	}, engine.JobOutput{})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("execute = %+v, %v", result, err)
	}
	calls, traceText := serviceCalls(t, trace)
	if len(calls) != 7 {
		t.Fatalf("runtime calls = %#v", calls)
	}
	networkCreate, serviceRun, jobRun := calls[0], calls[1], calls[3]
	if !reflect.DeepEqual(networkCreate[:2], []string{"network", "create"}) {
		t.Fatalf("network creation = %#v", networkCreate)
	}
	network := networkCreate[len(networkCreate)-1]
	if optionValue(networkCreate, "--label") != "nod.run=run-1" ||
		optionValue(serviceRun, "--network") != network || optionValue(jobRun, "--network") != network ||
		optionValue(jobRun, "--network-alias") != "build" {
		t.Fatalf("network configuration: %#v", calls)
	}
	serviceName, jobName := optionValue(serviceRun, "--name"), optionValue(jobRun, "--name")
	if serviceName == "" || jobName == "" || serviceName == jobName ||
		optionValue(serviceRun, "--network-alias") != "postgres" ||
		!strings.Contains(strings.Join(serviceRun, " "), "--network-alias database") ||
		optionValue(serviceRun, "--mount") != "type=bind,source="+workspace+",target=/workspace" ||
		!strings.Contains(strings.Join(serviceRun, " "), "--pull=never") {
		t.Fatalf("service arguments = %#v", serviceRun)
	}
	if !reflect.DeepEqual(calls[2], []string{"inspect", serviceName}) ||
		!reflect.DeepEqual(calls[4], []string{"rm", "--force", "--volumes", jobName}) ||
		!reflect.DeepEqual(calls[5], []string{"rm", "--force", "--volumes", serviceName}) ||
		!reflect.DeepEqual(calls[6], []string{"network", "rm", network}) {
		t.Fatalf("cleanup calls = %#v", calls[2:])
	}
	if !strings.Contains(traceText, "service-env:from-job|service|unset\n") ||
		!strings.Contains(traceText, "job-env:only-for-job\n") ||
		strings.Contains(strings.Join(serviceRun, " "), "PRIVATE_TOKEN") {
		t.Fatalf("service/job environment boundary: %s", traceText)
	}
}

func TestMultipleServicesUseTheSameAttemptNetwork(t *testing.T) {
	backend, trace := serviceTestBackend(t, "")
	job := workflow.Job{
		ID: "job", Action: workflow.Command{Image: "client", Path: "sh"},
		Services: []workflow.Service{
			{Image: "postgres", Aliases: []string{"database"}},
			{Image: "redis", Aliases: []string{"cache"}},
		},
	}
	_, err := backend.Execute(context.Background(), engine.JobInvocation{
		Job: job, Workspace: t.TempDir(), Identity: engine.JobIdentity{RunID: "run-1"},
	}, engine.JobOutput{})
	if err != nil {
		t.Fatal(err)
	}
	calls, _ := serviceCalls(t, trace)
	if len(calls) != 9 {
		t.Fatalf("runtime calls = %#v", calls)
	}
	network := calls[0][len(calls[0])-1]
	first, second := optionValue(calls[1], "--name"), optionValue(calls[2], "--name")
	if optionValue(calls[1], "--network") != network || optionValue(calls[2], "--network") != network ||
		optionValue(calls[4], "--network") != network ||
		optionValue(calls[1], "--network-alias") != "database" ||
		optionValue(calls[2], "--network-alias") != "cache" ||
		!reflect.DeepEqual(calls[3], []string{"inspect", first, second}) ||
		!reflect.DeepEqual(calls[6], []string{"rm", "--force", "--volumes", second}) ||
		!reflect.DeepEqual(calls[7], []string{"rm", "--force", "--volumes", first}) {
		t.Fatalf("service networking/cleanup = %#v", calls)
	}
}

func TestServiceOverridesDoNotReceiveJobSecrets(t *testing.T) {
	backend, trace := serviceTestBackend(t, "")
	token, err := secret.NewValue([]byte("job-secret"))
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{
		ID: "job", Action: workflow.Command{Image: "client", Path: "sh", Env: map[string]string{"PRIVATE_TOKEN": "job-default"}},
		Services: []workflow.Service{{Image: "service", Variables: map[string]string{"PRIVATE_TOKEN": "service-only"}}},
	}
	_, err = backend.Execute(context.Background(), engine.JobInvocation{
		Job: job, Workspace: t.TempDir(), Secrets: map[string]secret.Value{"PRIVATE_TOKEN": token},
	}, engine.JobOutput{})
	if err != nil {
		t.Fatal(err)
	}
	_, traceText := serviceCalls(t, trace)
	if !strings.Contains(traceText, "service-env:unset|unset|service-only\n") ||
		!strings.Contains(traceText, "job-env:job-secret\n") {
		t.Fatalf("secret boundary = %s", traceText)
	}
}

func TestServiceCleanupUsesJobRuntimeEnvironment(t *testing.T) {
	backend, _ := serviceTestBackend(t, "require-env")
	job := workflow.Job{
		ID: "job", Action: workflow.Command{Image: "client", Path: "sh", Env: map[string]string{"CONTEXT_MARKER": "from-job"}},
		Services: []workflow.Service{{Image: "service"}},
	}
	if _, err := backend.Execute(context.Background(), engine.JobInvocation{
		Job: job, Workspace: t.TempDir(), Identity: engine.JobIdentity{RunID: "run-1"},
	}, engine.JobOutput{}); err != nil {
		t.Fatalf("runtime environment changed during cleanup: %v", err)
	}
}

func TestFailedSecondServiceRemovesEarlierServices(t *testing.T) {
	backend, trace := serviceTestBackend(t, "second-fail")
	job := workflow.Job{
		ID: "job", Action: workflow.Command{Image: "client", Path: "sh"},
		Services: []workflow.Service{{Image: "postgres"}, {Image: "redis"}},
	}
	result, err := backend.Execute(context.Background(), engine.JobInvocation{
		Job: job, Workspace: t.TempDir(), Identity: engine.JobIdentity{RunID: "run-1"},
	}, engine.JobOutput{})
	if err != nil || result.FailureKind != workflow.FailureRunnerSystem {
		t.Fatalf("second service startup = %+v, %v, want runner system failure", result, err)
	}
	calls, _ := serviceCalls(t, trace)
	if len(calls) != 7 {
		t.Fatalf("runtime calls = %#v", calls)
	}
	first, second := optionValue(calls[1], "--name"), optionValue(calls[2], "--name")
	if !reflect.DeepEqual(calls[4], []string{"rm", "--force", "--volumes", second}) ||
		!reflect.DeepEqual(calls[5], []string{"rm", "--force", "--volumes", first}) ||
		!reflect.DeepEqual(calls[6][:2], []string{"network", "rm"}) {
		t.Fatalf("partial startup cleanup = %#v", calls)
	}
}

func TestServiceStartupAndCleanupFailures(t *testing.T) {
	for _, mode := range []string{"network-fail", "start-fail", "timeout", "canceled", "remove-fail", "timeout-remove-fail"} {
		t.Run(mode, func(t *testing.T) {
			runtimeMode := mode
			if mode == "canceled" {
				runtimeMode = "timeout"
			}
			backend, trace := serviceTestBackend(t, runtimeMode)
			job := workflow.Job{
				ID: "job", Action: workflow.Command{Image: "client", Path: "sh"},
				Services: []workflow.Service{{Image: "postgres", Aliases: []string{"database"}}},
			}
			if mode == "timeout" {
				job.Action.Timeout = 100 * time.Millisecond
			}
			ctx := context.Background()
			if mode == "canceled" || mode == "timeout-remove-fail" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
			}
			var stderr bytes.Buffer
			output := engine.JobOutput{}
			if mode == "start-fail" {
				output.Stderr = &stderr
			}
			result, err := backend.Execute(ctx, engine.JobInvocation{
				Job: job, Workspace: t.TempDir(), Identity: engine.JobIdentity{RunID: "run-1"},
			}, output)
			switch mode {
			case "timeout-remove-fail":
				if !errors.Is(err, engine.ErrWorkspaceBusy) || errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("cleanup after timeout = %v, want workspace busy without cancellation identity", err)
				}
			case "canceled":
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("cancellation error = %v", err)
				}
			case "timeout":
				if err != nil || result.ExitCode != timeoutExitCode || result.FailureKind != workflow.FailureJobTimeout {
					t.Fatalf("timeout = %+v, %v", result, err)
				}
			case "remove-fail":
				if !errors.Is(err, engine.ErrWorkspaceBusy) {
					t.Fatalf("cleanup error = %v, want workspace busy", err)
				}
			default:
				if err != nil || result.ExitCode != 0 || result.FailureKind != workflow.FailureRunnerSystem {
					t.Fatalf("%s = %+v, %v, want runner system failure", mode, result, err)
				}
				if mode == "start-fail" && stderr.String() != "start service \"postgres\": exit status 4\n" {
					t.Fatalf("service failure output = %q", stderr.String())
				}
			}
			calls, _ := serviceCalls(t, trace)
			last := calls[len(calls)-1]
			if len(last) != 3 || last[0] != "network" || last[1] != "rm" {
				t.Fatalf("network was not cleaned up: %#v", calls)
			}
			if mode != "remove-fail" {
				for _, call := range calls {
					if len(call) >= 2 && call[0] == "run" && call[1] == "--rm" {
						t.Fatalf("job started after %s: %#v", mode, calls)
					}
				}
			}
		})
	}
}

func TestServicesRequireImageAndValidConfiguration(t *testing.T) {
	backend, _ := serviceTestBackend(t, "")
	job := workflow.Job{ID: "job", Action: workflow.Command{Path: "sh"}, Services: []workflow.Service{{Image: "postgres"}}}
	diagnostics, err := backend.Check(context.Background(), job)
	if err != nil || len(diagnostics) != 1 || diagnostics[0].Code != "oci.services.image" {
		t.Fatalf("no image: %#v, %v", diagnostics, err)
	}
	if _, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{}); err == nil {
		t.Fatal("executed services without a job image")
	}
	job.Action.Image = "client"
	job.Services[0] = workflow.Service{Image: "bad image", Aliases: []string{"bad alias"}, Variables: map[string]string{"BAD=NAME": "x"}}
	diagnostics, err = backend.Check(context.Background(), job)
	if err != nil || len(diagnostics) != 3 {
		t.Fatalf("invalid service: %#v, %v", diagnostics, err)
	}
	job.Services[0] = workflow.Service{Image: "postgres", Variables: map[string]string{"DOCKER_HOST": "tcp://other-host"}}
	diagnostics, err = backend.Check(context.Background(), job)
	if err != nil || len(diagnostics) != 1 || diagnostics[0].Code != "oci.services.environment" {
		t.Fatalf("runtime control override: %#v, %v", diagnostics, err)
	}
	job.Services[0].Variables = nil
	token, err := secret.NewValue([]byte("other-host"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Execute(context.Background(), engine.JobInvocation{
		Job: job, Secrets: map[string]secret.Value{"DOCKER_HOST": token},
	}, engine.JobOutput{}); err == nil || !strings.Contains(err.Error(), "OCI runtime variable") {
		t.Fatalf("runtime control secret error = %v", err)
	}
}

func TestPruneRemovesRunServiceNetworks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint("network-removal-fails=", fail), func(t *testing.T) {
			dir := t.TempDir()
			trace := filepath.Join(dir, "trace")
			fakeRuntime := filepath.Join(dir, "runtime")
			script := fmt.Sprintf(`#!/bin/sh
	printf '%%s\n' "$*" >> %q
	if [ "$1" = ps ]; then printf 'job-id\nservice-id\n'; fi
	if [ "$1" = network ] && [ "$2" = ls ]; then printf 'network-id\n'; fi
	if [ "$1" = network ] && [ "$2" = rm ] && [ %q = true ]; then exit 7; fi
	exit 0
	`, trace, fmt.Sprint(fail))
			if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			backend, err := New(&localBackend{}, Options{Workspace: t.TempDir(), Runtime: fakeRuntime})
			if err != nil {
				t.Fatal(err)
			}
			err = backend.RemoveRunContainers(context.Background(), []string{"run-1"})
			if (err != nil) != fail {
				t.Fatalf("prune error = %v, want failure %v", err, fail)
			}
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			want := "ps --all --quiet --filter label=nod.run=run-1\n" +
				"rm --force --volumes job-id\nrm --force --volumes service-id\n" +
				"network ls --quiet --filter label=nod.run=run-1\n" +
				"network rm network-id\n"
			if string(data) != want {
				t.Fatalf("prune calls = %q, want %q", data, want)
			}
		})
	}
}

func TestMissingServiceNetworkIsAlreadyRemoved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	for _, test := range []struct {
		message string
		missing bool
	}{
		{"Error response from daemon: network missing not found", true},
		{"Error: unable to find network with name or ID missing: network not found", true},
		{"Error: No such network: missing", true},
		{"network driver error: network not found", false},
	} {
		t.Run(test.message, func(t *testing.T) {
			fakeRuntime := filepath.Join(t.TempDir(), "runtime")
			script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' %q >&2\nexit 1\n", test.message)
			if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			err := removeNetwork(context.Background(), fakeRuntime, nil, "missing")
			if (err == nil) != test.missing {
				t.Fatalf("remove error = %v, want already removed %v", err, test.missing)
			}
		})
	}
}

func TestContainerCleanupRetriesPodmanStopTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	for _, mode := range []string{"removed", "missing", "failure"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			trace := filepath.Join(dir, "trace")
			fakeRuntime := filepath.Join(dir, "runtime")
			script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
if [ "$1" = rm ] && [ "$4" = service ]; then
  if [ ! -f %q ]; then
    touch %q
    echo 'cannot remove container service as it could not be stopped: given PID did not die within timeout' >&2
    exit 125
  fi
  case %q in
    missing) echo 'Error: No such container: service' >&2; exit 1 ;;
    failure) echo 'removal denied' >&2; exit 1 ;;
  esac
fi
exit 0
`, trace, filepath.Join(dir, "retried"), filepath.Join(dir, "retried"), mode)
			if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			backend := &Backend{}
			err := backend.cleanup(fakeRuntime, "job", workflow.Command{Image: "client"}, t.TempDir(), true, nil,
				serviceResources{network: "network", containers: []string{"service", "other-service"}})
			if mode == "failure" {
				if !errors.Is(err, engine.ErrWorkspaceBusy) || !strings.Contains(err.Error(), "removal denied") {
					t.Fatalf("cleanup = %v, want workspace busy with removal error", err)
				}
			} else if err != nil {
				t.Fatalf("cleanup after transient stop timeout = %v", err)
			}
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			want := "rm --force --volumes job\nrm --force --volumes other-service\nrm --force --volumes service\nrm --force --volumes service\nnetwork rm network\n"
			if string(data) != want {
				t.Fatalf("cleanup calls = %q, want %q", data, want)
			}
		})
	}
}

func TestRemoveContainersPreservesFailuresAndCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	for _, mode := range []string{"permanent", "stop-timeout"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			trace := filepath.Join(dir, "trace")
			fakeRuntime := filepath.Join(dir, "runtime")
			message := "permission denied"
			if mode == "stop-timeout" {
				message = "given PID did not die within timeout"
			}
			script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
if [ "$4" = first ]; then echo %q >&2; exit 125; fi
exit 0
`, trace, message)
			if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "stop-timeout" {
				ctx, cancel = context.WithTimeout(ctx, 600*time.Millisecond)
				defer cancel()
			}
			err := removeContainers(ctx, fakeRuntime, nil, "first", "second")
			if err == nil || !strings.Contains(err.Error(), message) {
				t.Fatalf("remove = %v, want original failure", err)
			}
			data, readErr := os.ReadFile(trace)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if mode == "stop-timeout" {
				if !errors.Is(err, context.DeadlineExceeded) || strings.Count(string(data), "rm --force --volumes first\n") < 2 {
					t.Fatalf("stop timeout was not retried until cancellation: %v, calls %q", err, data)
				}
			} else if string(data) != "rm --force --volumes first\nrm --force --volumes second\n" {
				t.Fatalf("permanent failure was retried or skipped later container: %q", data)
			}
		})
	}
}
