package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/configpath"
	"github.com/azinke/nodra/internal/privatefs"
	"github.com/azinke/nodra/pkg/backend/local"
	"github.com/azinke/nodra/pkg/backend/oci"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/spf13/cobra"
)

func (app *application) runnerFile(cmd *cobra.Command) (string, error) {
	file, err := cmd.Flags().GetString("runners")
	if err != nil {
		return "", err
	}
	if cmd.Flags().Changed("runners") {
		return file, nil
	}
	if backend := cmd.Flags().Lookup("backend"); backend != nil && backend.Changed && backend.Value.String() == "local" {
		return "", nil
	}
	file, err = app.defaultRunnerPath()
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect user runner configuration: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("user runner configuration must be a regular file, not a symlink")
	}
	for _, entry := range []struct {
		path      string
		directory bool
	}{{filepath.Dir(file), true}, {file, false}} {
		info, err := os.Lstat(entry.path)
		if err != nil {
			return "", fmt.Errorf("inspect private runner configuration path %s: %w", entry.path, err)
		}
		if entry.directory && !info.IsDir() {
			return "", fmt.Errorf("runner configuration directory %s must not be a symlink", entry.path)
		}
		f, err := os.Open(entry.path)
		if err != nil {
			return "", fmt.Errorf("open private runner configuration path: %w", err)
		}
		err = errors.Join(privatefs.Check(f, entry.directory), f.Close())
		if err != nil {
			return "", fmt.Errorf("user runner configuration must be private: %w", err)
		}
	}
	return file, nil
}

func (app *application) defaultRunnerPath() (string, error) {
	var file string
	var err error
	if app.options.UserConfig != "" {
		user := app.options.UserConfig
		if !filepath.IsAbs(user) {
			dir := app.options.Dir
			if dir == "" {
				dir = "."
			}
			dir, err = filepath.Abs(dir)
			if err != nil {
				return "", fmt.Errorf("resolve user configuration directory: %w", err)
			}
			user = filepath.Join(dir, user)
		}
		file = filepath.Join(filepath.Dir(user), "runners.yaml")
	} else {
		root, err := os.UserConfigDir()
		if err != nil {
			return "", fmt.Errorf("find user runner configuration: %w", err)
		}
		file = filepath.Join(root, "nod", "runners.yaml")
	}
	file, err = configpath.DefaultYAML(file)
	if err != nil {
		return "", fmt.Errorf("inspect user runner configuration: %w", err)
	}
	return file, nil
}

func (app *application) executionBackends(s settings.Settings, environment map[string]string, config *runnerConfig) (map[string]engine.Backend, bool, error) {
	automatic, err := app.executionBackend(s, environment)
	if err != nil {
		return nil, false, err
	}
	backends := map[string]engine.Backend{"local": automatic}
	if config == nil {
		return backends, false, nil
	}
	baseEnv := app.executionEnvironment(s, environment)
	hasOCI := false
	names := make([]string, 0, len(config.Runners))
	for name := range config.Runners {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		profile := config.Runners[name]
		if profile.Executor == "auto" {
			continue
		}
		shell, err := local.New(local.Options{
			Workspace: s.Workspace, GracePeriod: s.GracePeriod, Environment: baseEnv,
			Isolated: s.Isolation != "shared", RejectImages: profile.Executor == "shell",
			Attach: app.attach, KeepAttachedShell: app.keepAttachedShell, FailureShellWait: app.failureShellWait, OnFailureShell: app.openFailureShell,
		})
		if err != nil {
			return nil, false, fmt.Errorf("configure runner %q: %w", name, err)
		}
		var backend engine.Backend = shell
		if profile.Executor == "oci" {
			hasOCI = true
			options := profile.ociOptions()
			options.Workspace = s.Workspace
			options.Environment = baseEnv
			options.RegistryCredentials = app.registryPullCredentials(s)
			runtimeBase := baseEnv
			if options.RegistryCredentials != nil {
				runtimeBase = app.executionEnvironment(s, nil)
			}
			options.RuntimeEnvironment = app.ociRuntimeEnvironment(runtimeBase)
			options.RegistryWorkspaceRoots = registryWorkspaceRoots(s)
			options.Offline = s.Offline
			options.DefaultImageShellStdin = s.Frontend == "gitlab"
			options.SecurityOptions = slices.Concat(options.SecurityOptions, app.securityOptions)
			options.Attach = app.attach
			options.KeepAttachedShell = app.keepAttachedShell
			options.FailureShell = app.failureShell
			options.FailureShellWait = app.failureShellWait
			options.OnFailureShell = app.openFailureShell
			for index := range profile.OCI.Devices {
				device := &profile.OCI.Devices[index]
				device.resolved, device.resolveErr = filepath.EvalSymlinks(device.Source)
				if device.resolveErr == nil {
					device.info, device.resolveErr = os.Stat(device.resolved)
				}
				if device.resolveErr == nil {
					options.Devices[index].Source = device.resolved
				}
			}
			backend, err = oci.New(shell, options)
			if err != nil {
				return nil, false, fmt.Errorf("configure runner %q: %w", name, err)
			}
			if profile.Pool != "" {
				backend = pooledOCIBackend{Backend: backend, profile: profile, name: name}
			}
		}
		backends[profile.Executor+"/"+name] = backend
	}
	return backends, hasOCI, nil
}

func (app *application) ociRuntimeEnvironment(base map[string]string) map[string]string {
	environment := make(map[string]string)
	if path, ok := base["PATH"]; ok {
		environment["PATH"] = path
	}
	for _, name := range []string{"HOME", "TMPDIR", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		if value, ok := app.options.LookupEnv(name); ok {
			environment[name] = value
		}
	}
	return environment
}

func ociLimits(limits *runnerBudget) oci.Limits {
	if limits == nil {
		return oci.Limits{}
	}
	return oci.Limits{MilliCPU: int64(limits.CPU), MemoryBytes: int64(limits.Memory)}
}

type pooledOCIBackend struct {
	engine.Backend
	profile runnerProfile
	name    string
}

func (backend pooledOCIBackend) NeedsWritableWorkspace(job workflow.Job) bool {
	checker, ok := backend.Backend.(engine.WritableWorkspaceBackend)
	return ok && checker.NeedsWritableWorkspace(job)
}

func (backend pooledOCIBackend) UsesContainerWorkspace(job workflow.Job) bool {
	checker, ok := backend.Backend.(engine.ContainerWorkspaceBackend)
	return ok && checker.UsesContainerWorkspace(job)
}

func (backend pooledOCIBackend) Check(ctx context.Context, job workflow.Job) ([]workflow.Diagnostic, error) {
	diagnostics, err := backend.Backend.Check(ctx, job)
	if err != nil {
		return diagnostics, err
	}
	for _, device := range backend.profile.OCI.Devices {
		err := device.verify()
		if err != nil {
			diagnostics = append(diagnostics, workflow.Diagnostic{
				Severity: workflow.SeverityError, Code: "plan.runner.device",
				Message: fmt.Sprintf("runner %q device %q is unavailable: %v", backend.name, device.Source, err), JobID: job.ID,
			})
		}
	}
	if len(job.Services) == 0 {
		return diagnostics, nil
	}

	message := ""
	if backend.profile.ServiceLimits == nil {
		message = "service containers require service_limits on a pooled OCI runner"
	} else {
		services := int64(len(job.Services))
		resources, limits, service := backend.profile.Resources, backend.profile.Limits, backend.profile.ServiceLimits
		if services > (int64(resources.CPU)-int64(limits.CPU))/int64(service.CPU) ||
			services > (int64(resources.Memory)-int64(limits.Memory))/int64(service.Memory) {
			message = "job and service limits exceed the runner's reserved pool resources"
		}
	}
	if message != "" {
		diagnostics = append(diagnostics, workflow.Diagnostic{
			Severity: workflow.SeverityError, Code: "plan.runner.resources",
			Message: fmt.Sprintf("runner %q: %s", backend.name, message), JobID: job.ID,
		})
	}
	return diagnostics, nil
}

func (backend pooledOCIBackend) Execute(ctx context.Context, invocation engine.JobInvocation, output engine.JobOutput) (engine.JobResult, error) {
	for _, device := range backend.profile.OCI.Devices {
		if err := device.verify(); err != nil {
			return engine.JobResult{}, fmt.Errorf("%w: runner %q device %q: %w", engine.ErrExecutionNotStarted, backend.name, device.Source, err)
		}
	}
	return backend.Backend.Execute(ctx, invocation, output)
}

func (device runnerDevice) verify() error {
	if device.resolveErr != nil {
		return device.resolveErr
	}
	current, err := filepath.EvalSymlinks(device.Source)
	if err != nil {
		return err
	}
	info, err := os.Stat(current)
	if err != nil {
		return err
	}
	if filepath.Clean(current) != filepath.Clean(device.resolved) || device.info == nil || !os.SameFile(device.info, info) {
		return errors.New("device changed since runner initialization; restart nod")
	}
	return nil
}
