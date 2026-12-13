package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/backend/oci"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestRunnerResourceConfiguration(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "runners.yaml")
	data := `pools:
  workstation:
    capacity: {cpu: 4, memory: 8GiB}
    devices: [board-a]
runners:
  container:
    executor: oci
    pool: workstation
    tags: [container]
    concurrency: 2
    resources: {cpu: 2.5, memory: 4GiB, exclusive: [board-a]}
    limits: {cpu: 2, memory: 3GiB}
    service_limits: {cpu: 0.5, memory: 1GiB}
    oci: {runtime: podman, platform: linux/arm64}
`
	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	config, err := loadRunners(dir, file)
	if err != nil {
		t.Fatal(err)
	}
	runner := config.Runners["container"]
	if runner.Resources.CPU != 2500 || runner.Resources.Memory != 4<<30 ||
		runner.ServiceLimits.CPU != 500 || config.Pools["workstation"].Capacity.Memory != 8<<30 ||
		config.profiles()["container"].Backend != "oci/container" {
		t.Fatalf("incorrect runner quantities: %#v %#v", runner, config.Pools)
	}
}

func TestRunnerPoolStateDoesNotDependOnUserConfig(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("XDG_STATE_HOME is used on Unix outside macOS")
	}
	dir := t.TempDir()
	state := filepath.Join(dir, "shared-state")
	lookup := func(name string) (string, bool) {
		if name == "XDG_STATE_HOME" {
			return state, true
		}
		return "", false
	}
	for _, config := range []string{filepath.Join(dir, "one", "config.yaml"), filepath.Join(dir, "two", "config.yaml")} {
		app := application{options: Options{UserConfig: config, LookupEnv: lookup}}
		root, err := app.runnerStateRoot()
		if err != nil {
			t.Fatal(err)
		}
		if root != filepath.Join(state, "nod", "runner-pools") {
			t.Fatalf("user config %s selected a different pool state: %s", config, root)
		}
	}
}

func TestRunnerResourceConfigurationRejectsAmbiguity(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "runners.yaml")
	for name, data := range map[string]string{
		"auto OCI options":  "runners: {x: {executor: auto, concurrency: 1, oci: {runtime: podman}}}",
		"shell limits":      "runners: {x: {executor: shell, concurrency: 1, limits: {cpu: 1}}}",
		"missing pool":      "runners: {x: {executor: shell, concurrency: 1, pool: absent}}",
		"bad cpu":           "pools: {p: {capacity: {cpu: 0.0001, memory: 2GiB}}}\nrunners: {x: {executor: auto, concurrency: 1}}",
		"bad memory":        "pools: {p: {capacity: {cpu: 1, memory: 2GB}}}\nrunners: {x: {executor: auto, concurrency: 1}}",
		"unpooled device":   "runners: {x: {executor: oci, concurrency: 1, oci: {devices: [{source: /dev/a}]}}}",
		"elevated untagged": "runners: {x: {executor: oci, concurrency: 1, run_untagged: true, oci: {privileged: true}}}",
		"untagged security": "runners: {x: {executor: oci, concurrency: 1, run_untagged: true, oci: {security_opt: [label=disable]}}}",
		"unknown device":    "pools: {p: {capacity: {cpu: 2, memory: 2GiB}}}\nrunners: {x: {executor: shell, concurrency: 1, pool: p, resources: {cpu: 1, memory: 1GiB, exclusive: [missing]}}}",
		"oversized":         "pools: {p: {capacity: {cpu: 2, memory: 2GiB}}}\nrunners: {x: {executor: shell, concurrency: 1, pool: p, resources: {cpu: 3, memory: 1GiB}}}",
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}

			if _, err := loadRunners(dir, file); err == nil {
				t.Fatalf("accepted invalid configuration: %s", data)
			}
		})
	}
}

func TestOCIRunnerStructureValidatedByAllCommands(t *testing.T) {
	dir := t.TempDir()
	workflowPath := filepath.Join(dir, "nod.workflow.json")
	if err := os.WriteFile(workflowPath, []byte(`{"version":1,"jobs":[{"id":"test","command":{"path":"true"}}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		name, options, diagnostic string
	}{
		{"platform", "platform: broken", "OCI platform must have the form os/architecture[/variant]"},
		{"mount", "mounts: [{source: relative, target: /data}]", "OCI mounts require absolute paths"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			file := filepath.Join(dir, "runners.yaml")
			profile := "runners: {container: {executor: oci, concurrency: 1, oci: {" + fixture.options + "}}}\n"
			if err := os.WriteFile(file, []byte(profile), 0600); err != nil {
				t.Fatal(err)
			}
			for _, command := range [][]string{{"doctor"}, {"runners", "list"}, {"plan"}, {"run", "--simulate"}} {
				args := append(command, "--runners", file, "--format=json")
				code, stdout, stderr := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, args...)
				if code != 2 || stderr != "" || !strings.Contains(stdout, fixture.diagnostic) {
					t.Errorf("%v exit=%d stdout=%q stderr=%q", command, code, stdout, stderr)
				}
			}
		})
	}
}

type runnerTestBackend struct{}

func (runnerTestBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (runnerTestBackend) Execute(context.Context, engine.JobInvocation, engine.JobOutput) (engine.JobResult, error) {
	return engine.JobResult{}, nil
}

func TestPooledOCIBackendForwardsWorkspaceRequirements(t *testing.T) {
	backend, err := oci.New(runnerTestBackend{}, oci.Options{Workspace: t.TempDir(), RequireImage: true, DefaultImage: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	pooled := pooledOCIBackend{Backend: backend}
	if !pooled.NeedsWritableWorkspace(workflow.Job{}) {
		t.Fatal("pooled runner lost its default image workspace requirement")
	}
}

func TestHardwareDeviceReservations(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("shared pools require Linux")
	}
	nullInfo, err := os.Stat("/dev/null")
	if err != nil {
		t.Skipf("standard device unavailable: %v", err)
	}
	zeroInfo, err := os.Stat("/dev/zero")
	if err != nil {
		t.Skipf("standard device unavailable: %v", err)
	}
	nullKey, err := hardwareDeviceKey(nullInfo)
	if err != nil || nullKey == "" {
		t.Fatalf("null device identity: %q %v", nullKey, err)
	}
	zeroKey, err := hardwareDeviceKey(zeroInfo)
	if err != nil || zeroKey == "" || zeroKey == nullKey {
		t.Fatalf("distinct device identity: %q %v", zeroKey, err)
	}
	file := filepath.Join(t.TempDir(), "ordinary")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if key, err := hardwareDeviceKey(info); err != nil || key != "" {
		t.Fatalf("ordinary file has hardware identity: %q %v", key, err)
	}
}

func TestPooledRunnerRejectsChangedDevice(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("device symlinks require Unix semantics")
	}
	dir := t.TempDir()
	first, second, link := filepath.Join(dir, "first"), filepath.Join(dir, "second"), filepath.Join(dir, "device")
	for _, file := range []string{first, second} {
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(first, link); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(link)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	device := runnerDevice{Source: link, resolved: resolved, info: info}
	if err := device.verify(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(second, link); err != nil {
		t.Fatal(err)
	}
	backend := pooledOCIBackend{Backend: runnerTestBackend{}, name: "test", profile: runnerProfile{OCI: &runnerOCI{Devices: []runnerDevice{device}}}}
	if _, err := backend.Execute(context.Background(), engine.JobInvocation{}, engine.JobOutput{}); !errors.Is(err, engine.ErrExecutionNotStarted) {
		t.Fatalf("changed device was accepted: %v", err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(first, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(second, first); err != nil {
		t.Fatal(err)
	}
	if err := device.verify(); err == nil {
		t.Fatal("replacement at the same path was accepted")
	}
}

func TestPooledRunnerAccountsForServiceLimits(t *testing.T) {
	backend := pooledOCIBackend{
		Backend: runnerTestBackend{}, name: "test",
		profile: runnerProfile{
			OCI: &runnerOCI{}, Resources: &runnerResources{CPU: 2000, Memory: 4 << 30},
			Limits:        &runnerBudget{CPU: 1000, Memory: 2 << 30},
			ServiceLimits: &runnerBudget{CPU: 500, Memory: 1 << 30},
		},
	}
	job := workflow.Job{ID: "job", Services: []workflow.Service{{Image: "db"}, {Image: "cache"}}}
	diagnostics, err := backend.Check(context.Background(), job)
	if err != nil || len(diagnostics) != 0 {
		t.Fatalf("services fit: %#v %v", diagnostics, err)
	}
	job.Services = append(job.Services, workflow.Service{Image: "third"})
	diagnostics, err = backend.Check(context.Background(), job)
	if err != nil || len(diagnostics) != 1 || diagnostics[0].Code != "plan.runner.resources" {
		t.Fatalf("oversized services accepted: %#v %v", diagnostics, err)
	}
	backend.profile.ServiceLimits = nil
	diagnostics, err = backend.Check(context.Background(), job)
	if err != nil || len(diagnostics) != 1 || diagnostics[0].Code != "plan.runner.resources" {
		t.Fatalf("unbounded services accepted: %#v %v", diagnostics, err)
	}
}
