// Package oci runs image-backed jobs through an installed OCI container CLI
// and delegates jobs without images to the local process backend.
package oci

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/backend/local"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

const timeoutExitCode = 124
const cleanupGracePeriod = 2 * time.Second

type Options struct {
	Workspace   string
	Runtime     string
	Environment map[string]string
	Offline     bool
}

type Backend struct {
	local       engine.Backend
	workspace   string
	runtime     string
	environment map[string]string
	offline     bool
}

var _ engine.Backend = (*Backend)(nil)

func New(local engine.Backend, options Options) (*Backend, error) {
	if local == nil {
		return nil, errors.New("local backend is required")
	}
	workspace := options.Workspace
	if workspace == "" {
		workspace = "."
	}
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return nil, fmt.Errorf("resolve OCI workspace: %w", err)
	}
	if resolved, resolveErr := filepath.EvalSymlinks(workspace); resolveErr == nil {
		workspace = resolved
	}
	if err := validateEnvironment(options.Environment); err != nil {
		return nil, err
	}
	return &Backend{
		local: local, workspace: workspace, runtime: options.Runtime,
		environment: cloneEnvironment(options.Environment),
		offline:     options.Offline,
	}, nil
}

// Check validates a job against the configured workspace.
func (backend *Backend) Check(ctx context.Context, job workflow.Job) ([]workflow.Diagnostic, error) {
	if job.Action.Image == "" {
		if len(job.Services) > 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return []workflow.Diagnostic{{
				Severity: workflow.SeverityError, Code: "oci.services.image",
				Message: "service containers require a job image", JobID: job.ID,
			}}, nil
		}
		return backend.local.Check(ctx, job)
	}
	return backend.check(ctx, job, backend.workspace)
}

// check validates an image job whose command directory is bound to the host
// workspace that will be mounted.
func (backend *Backend) check(ctx context.Context, job workflow.Job, workspace string) ([]workflow.Diagnostic, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var diagnostics []workflow.Diagnostic
	add := func(code, message string) {
		diagnostics = append(diagnostics, workflow.Diagnostic{
			Severity: workflow.SeverityError, Code: code, Message: message, JobID: job.ID,
		})
	}
	if strings.ContainsAny(job.Action.Image, "\x00\r\n") || strings.TrimSpace(job.Action.Image) == "" {
		add("oci.image.invalid", "container image name must be non-empty and contain no control characters")
	}
	for index, service := range job.Services {
		if strings.TrimSpace(service.Image) == "" || strings.HasPrefix(service.Image, "-") ||
			strings.ContainsAny(service.Image, "\x00\r\n\t ") {
			add("oci.services.image", fmt.Sprintf("service %d must have a valid, non-empty image name", index+1))
		}
		for _, alias := range service.Aliases {
			if alias == "" || strings.HasPrefix(alias, "-") || strings.ContainsAny(alias, "\x00\r\n\t ,/") {
				add("oci.services.alias", fmt.Sprintf("service %d has an invalid network alias", index+1))
				break
			}
		}
		if err := validateEnvironment(service.Variables); err != nil {
			add("oci.services.environment", fmt.Sprintf("service %d: %s", index+1, err))
		}
		for name := range service.Variables {
			if runtimeControlVariable(name) {
				add("oci.services.environment", fmt.Sprintf("service %d cannot override OCI runtime variable %q; set it at job level", index+1, name))
				break
			}
		}
	}
	if strings.TrimSpace(job.Action.Path) == "" || strings.IndexByte(job.Action.Path, 0) >= 0 {
		add("oci.command.path", "container entrypoint must be non-empty and contain no NUL bytes")
	}
	for _, arg := range job.Action.Args {
		if strings.IndexByte(arg, 0) >= 0 {
			add("oci.command.argument", "container arguments must not contain NUL bytes")
			break
		}
	}
	if len(job.Action.ImageEntrypoint) > 0 {
		if job.Action.ImageEntrypoint[0] == "" && len(job.Action.ImageEntrypoint) != 1 {
			add("oci.image.entrypoint", "an empty container entrypoint must be the only entry")
		}
		if shellEntrypoint(job.Action.ImageEntrypoint[0]) &&
			len(job.Action.ImageEntrypoint) > 1 &&
			(len(job.Action.ImageEntrypoint) != 2 || job.Action.ImageEntrypoint[1] != "-c") {
			add("oci.image.entrypoint", "shell entrypoints support only an optional -c argument")
		}
		for _, arg := range job.Action.ImageEntrypoint {
			if strings.ContainsRune(arg, 0) {
				add("oci.image.entrypoint", "container entrypoint entries must not contain NUL bytes")
				break
			}
		}
	}
	jobEnvironment := cloneEnvironment(backend.environment)
	for key, value := range job.Action.Env {
		setEnvironment(jobEnvironment, key, value)
	}
	if err := validateEnvironment(jobEnvironment); err != nil {
		add("oci.environment.invalid", err.Error())
	}
	hostDirectory, err := local.CommandDirectory(workspace, workflow.BindWorkspace(job.Action, workspace).Dir, true)
	if err != nil {
		add("oci.command.directory", err.Error())
	} else if info, statErr := os.Stat(hostDirectory); statErr != nil {
		add("oci.command.directory", fmt.Sprintf("cannot access container working directory %q: %v", hostDirectory, statErr))
	} else if !info.IsDir() {
		add("oci.command.directory", fmt.Sprintf("container working directory %q is not a directory", hostDirectory))
	}
	if strings.Contains(workspace, ",") {
		add("oci.workspace.path", "workspace paths containing commas cannot be mounted by the OCI runtime")
	}
	if _, err := backend.runtimePath(); err != nil {
		add("oci.runtime.missing", err.Error())
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return diagnostics, nil
}

func (backend *Backend) Execute(ctx context.Context, invocation engine.JobInvocation, output engine.JobOutput) (_ engine.JobResult, resultErr error) {
	job := invocation.Job
	if job.Action.Image == "" {
		if len(job.Services) > 0 {
			if err := ctx.Err(); err != nil {
				return engine.JobResult{}, fmt.Errorf("run OCI job: %w", err)
			}
			return engine.JobResult{}, errors.New("service containers require a job image")
		}
		return backend.local.Execute(ctx, invocation, output)
	}
	workspace := backend.workspace
	if invocation.Workspace != "" {
		workspace = invocation.Workspace
	}
	diagnostics, err := backend.check(ctx, job, workspace)
	if err != nil {
		return engine.JobResult{}, fmt.Errorf("check OCI job: %w", err)
	}
	if len(diagnostics) != 0 {
		return engine.JobResult{}, fmt.Errorf("invalid OCI job: %s", diagnostics[0].Message)
	}
	runtimePath, err := backend.runtimePath()
	if err != nil {
		return engine.JobResult{}, err
	}
	containerDirectory, err := containerDirectory(workspace, workflow.BindWorkspace(job.Action, workspace).Dir)
	if err != nil {
		return engine.JobResult{}, err
	}
	// Inside the container, the workspace is always mounted at /workspace.
	job.Action = workflow.BindWorkspace(job.Action, containerWorkspace)
	name, err := containerName(invocation.Identity.RunID)
	if err != nil {
		return engine.JobResult{}, err
	}

	environment := cloneEnvironment(backend.environment)
	forwarded := make(map[string]bool, len(backend.environment)+len(job.Action.Env)+len(invocation.Secrets))
	for name := range backend.environment {
		if !strings.EqualFold(name, "PATH") {
			forwarded[name] = true
		}
	}
	for key, value := range job.Action.Env {
		setEnvironment(environment, key, value)
		forwarded[key] = true
	}
	for key, value := range invocation.Secrets {
		if len(job.Services) > 0 && runtimeControlVariable(key) {
			return engine.JobResult{}, fmt.Errorf("service jobs cannot bind a secret to OCI runtime variable %q", key)
		}
		setEnvironment(environment, key, string(value.Reveal()))
		forwarded[key] = true
	}
	if err := validateEnvironment(environment); err != nil {
		return engine.JobResult{}, fmt.Errorf("invalid OCI job environment: %w", err)
	}
	runtimeEnvironment := environmentList(environment)
	variables := make([]string, 0, len(forwarded))
	for name := range forwarded {
		variables = append(variables, name)
	}
	sort.Strings(variables)

	runContext := ctx
	cancel := func() {}
	if job.Action.Timeout > 0 {
		runContext, cancel = context.WithTimeout(ctx, job.Action.Timeout)
	}
	defer cancel()
	var resources serviceResources
	defer func() {
		if err := backend.cleanup(runtimePath, name, job.Action.Image, workspace, invocation.Workspace != "", runtimeEnvironment, resources); err != nil {
			if errors.Is(resultErr, context.Canceled) || errors.Is(resultErr, context.DeadlineExceeded) {
				resultErr = fmt.Errorf("OCI job interrupted (%v); cleanup: %w", resultErr, err)
			} else {
				resultErr = errors.Join(resultErr, err)
			}
		}
	}()
	if len(job.Services) > 0 {
		if err := backend.startServices(runContext, runtimePath, job, invocation.Identity.RunID, name, workspace, output, &resources); err != nil {
			if runContext.Err() != nil {
				if ctx.Err() != nil {
					return engine.JobResult{}, fmt.Errorf("start OCI services: %w", ctx.Err())
				}
				if errors.Is(runContext.Err(), context.DeadlineExceeded) {
					return engine.JobResult{ExitCode: timeoutExitCode, FailureKind: workflow.FailureJobTimeout}, nil
				}
			}
			return engine.JobResult{}, err
		}
	}

	args := containerArguments(job, container{
		name: name, runID: invocation.Identity.RunID, workspace: workspace, directory: containerDirectory, network: resources.network,
	}, variables, backend.offline)

	command := exec.CommandContext(runContext, runtimePath, args...)
	configureRunCommand(command)
	command.Env = runtimeEnvironment
	command.Stdout = output.Stdout
	command.Stderr = output.Stderr
	if err := command.Run(); err != nil {
		if runContext.Err() != nil {
			if ctx.Err() != nil {
				return engine.JobResult{}, fmt.Errorf("run OCI job: %w", ctx.Err())
			}
			if errors.Is(runContext.Err(), context.DeadlineExceeded) {
				return engine.JobResult{ExitCode: timeoutExitCode, FailureKind: workflow.FailureJobTimeout}, nil
			}
			return engine.JobResult{}, fmt.Errorf("run OCI job: %w", runContext.Err())
		}
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return engine.JobResult{ExitCode: exitError.ExitCode()}, nil
		}
		return engine.JobResult{}, fmt.Errorf("run OCI runtime: %w", err)
	}
	if runContext.Err() != nil && ctx.Err() != nil {
		return engine.JobResult{}, fmt.Errorf("run OCI job: %w", ctx.Err())
	}
	return engine.JobResult{}, nil
}

func configureRunCommand(command *exec.Cmd) {
	command.Cancel = func() error {
		if runtime.GOOS == "windows" {
			return command.Process.Kill()
		}
		return command.Process.Signal(os.Interrupt)
	}
	command.WaitDelay = cleanupGracePeriod
}

const containerWorkspace = "/workspace"

// container describes one job container and its workspace mount.
type container struct {
	name      string
	runID     string
	workspace string
	directory string
	network   string
}

func containerArguments(job workflow.Job, target container, variables []string, offline bool) []string {
	args := []string{"run", "--rm", "--init"}
	entrypoint := job.Action.ImageEntrypoint
	if target.name != "" {
		args = append(args, "--name", target.name)
	}
	if target.runID != "" {
		args = append(args, "--label", runLabel+"="+target.runID)
	}
	if target.network != "" {
		args = append(args, "--network", target.network, "--network-alias", "build")
	}
	args = append(args,
		"--mount", "type=bind,source="+target.workspace+",target="+containerWorkspace,
		"--workdir", target.directory,
	)
	if offline {
		args = append(args, "--pull=never")
	}
	for _, name := range variables {
		args = append(args, "--env", name)
	}
	if len(entrypoint) > 0 {
		args = append(args, "--entrypoint", entrypoint[0], job.Action.Image)
		args = append(args, entrypoint[1:]...)
		if shellEntrypoint(entrypoint[0]) {
			if len(entrypoint) == 1 || entrypoint[len(entrypoint)-1] != "-c" {
				args = append(args, "-c")
			}
			return append(args, shellCommand(job.Action))
		}
		args = append(args, job.Action.Path)
		return append(args, job.Action.Args...)
	}
	args = append(args, "--entrypoint", job.Action.Path, job.Action.Image)
	return append(args, job.Action.Args...)
}

func shellEntrypoint(name string) bool {
	switch path.Base(name) {
	case "sh", "bash", "dash", "ash", "ksh", "zsh":
		return true
	default:
		return false
	}
}

// Shell entrypoints interpret the command as one shell expression, not argv.
func shellCommand(command workflow.Command) string {
	args := append([]string{command.Path}, command.Args...)
	for i, arg := range args {
		args[i] = "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
	}
	return "exec " + strings.Join(args, " ")
}

func (backend *Backend) runtimePath() (string, error) {
	if backend.runtime != "" && filepath.IsAbs(backend.runtime) {
		if executable(backend.runtime) {
			return backend.runtime, nil
		}
		return "", fmt.Errorf("OCI runtime %q is not an executable file", backend.runtime)
	}
	candidates := []string{backend.runtime}
	if backend.runtime == "" {
		candidates = []string{"podman", "docker"}
	}
	path, _ := lookupEnvironment(backend.environment, "PATH")
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if strings.ContainsRune(candidate, filepath.Separator) {
			if executable(candidate) {
				return candidate, nil
			}
			continue
		}
		for _, directory := range filepath.SplitList(path) {
			for _, name := range executableNames(candidate) {
				fullPath := filepath.Join(directory, name)
				if executable(fullPath) {
					return fullPath, nil
				}
			}
		}
	}
	if backend.runtime != "" {
		return "", fmt.Errorf("OCI runtime %q is not available on the configured PATH", backend.runtime)
	}
	return "", errors.New("neither podman nor docker is available on the configured PATH")
}

// containerDirectory maps a host command directory inside workspace to its
// path in the container.
func containerDirectory(workspace, directory string) (string, error) {
	hostPath, err := local.CommandDirectory(workspace, directory, true)
	if err != nil {
		return "", errors.New("container working directory must remain inside the workspace")
	}
	relative, err := filepath.Rel(workspace, hostPath)
	if err != nil {
		return "", fmt.Errorf("resolve container working directory: %w", err)
	}
	if relative == "." {
		return containerWorkspace, nil
	}
	return filepath.ToSlash(filepath.Join(containerWorkspace, relative)), nil
}

func executableNames(name string) []string {
	if runtime.GOOS != "windows" || strings.ContainsRune(name, '.') {
		return []string{name}
	}
	return []string{name + ".exe", name}
}

func executable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return runtime.GOOS == "windows" || info.Mode()&0111 != 0
}

func validateEnvironment(environment map[string]string) error {
	seen := make(map[string]string, len(environment))
	for name, value := range environment {
		if !secret.ValidEnvName(name) {
			return fmt.Errorf("environment variable name %q is invalid", name)
		}
		if strings.IndexByte(value, 0) >= 0 {
			return fmt.Errorf("environment variable %q contains a NUL byte", name)
		}
		key := name
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(name)
		}
		if previous, exists := seen[key]; exists {
			return fmt.Errorf("environment variables %q and %q are ambiguous", previous, name)
		}
		seen[key] = name
	}
	return nil
}

func lookupEnvironment(environment map[string]string, name string) (string, bool) {
	if value, ok := environment[name]; ok {
		return value, true
	}
	if runtime.GOOS != "windows" {
		return "", false
	}
	for key, value := range environment {
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}

func setEnvironment(environment map[string]string, name, value string) {
	if runtime.GOOS == "windows" {
		for existing := range environment {
			if strings.EqualFold(existing, name) {
				delete(environment, existing)
			}
		}
	}
	environment[name] = value
}

func cloneEnvironment(environment map[string]string) map[string]string {
	copy := make(map[string]string, len(environment))
	for key, value := range environment {
		copy[key] = value
	}
	return copy
}

func environmentList(environment map[string]string) []string {
	keys := make([]string, 0, len(environment))
	for key := range environment {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	values := make([]string, 0, len(environment))
	for _, key := range keys {
		values = append(values, key+"="+environment[key])
	}
	return values
}
