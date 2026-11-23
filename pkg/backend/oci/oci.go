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
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/azinke/nodra/pkg/backend/local"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/liveattach"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/secretfiles"
	"github.com/azinke/nodra/pkg/workflow"
)

const timeoutExitCode = 124
const cleanupGracePeriod = 2 * time.Second

type Options struct {
	// Attach publishes running containers for fresh live shells. Disconnected
	// exec processes may continue until mandatory job-container cleanup.
	Attach           *liveattach.Server
	FailureShell     string
	FailureShellWait time.Duration
	OnFailureShell   func(context.Context, engine.JobIdentity)
	Workspace        string
	Runtime          string
	Environment      map[string]string
	// RuntimeEnvironment is a non-secret, operator-owned client context. It is
	// not forwarded into containers and is recorded for workspace cleanup.
	RuntimeEnvironment map[string]string
	Offline            bool
	// RequireImage disables the legacy fallback to the local backend.
	RequireImage bool
	DefaultImage string
	Platform     string
	Privileged   bool
	Mounts       []Mount
	Devices      []Device
	// SecurityOptions are passed to every container as --security-opt.
	SecurityOptions []string
	Limits          Limits
	ServiceLimits   Limits

	// KeepAttachedShell preserves the container after command exit until its
	// active shell attachments close. It uses the command's POSIX shell or an
	// explicit FailureShell. Other commands run with ordinary attachment.
	KeepAttachedShell bool
}

// Limits are per-container limits. Zero leaves a resource unlimited.
type Limits struct {
	MilliCPU    int64
	MemoryBytes int64
}

type Mount struct {
	Source   string
	Target   string
	ReadOnly bool
}

type Device struct {
	Source      string
	Target      string
	Permissions string
}

type Backend struct {
	attach           *liveattach.Server
	failureShell     string
	failureShellWait time.Duration
	onFailureShell   func(context.Context, engine.JobIdentity)
	local            engine.Backend
	workspace        string
	runtime          string
	environment      map[string]string
	runtimeEnv       map[string]string
	offline          bool
	requireImage     bool
	defaultImage     string
	platform         string
	privileged       bool
	mounts           []Mount
	devices          []Device
	limits           Limits
	serviceLimits    Limits
	security         []string
	// relabel shares the workspace SELinux label with containers (:z).
	relabel bool

	keepAttachedShell bool
}

var _ engine.Backend = (*Backend)(nil)

func (*Backend) SupportsSecretFiles() bool { return secretfiles.PlatformSupported() }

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
	if err := validateEnvironment(options.RuntimeEnvironment); err != nil {
		return nil, err
	}
	for name := range options.RuntimeEnvironment {
		if !runtimeContextVariable(name) {
			return nil, fmt.Errorf("OCI runtime context variable %q is not supported", name)
		}
	}
	if options.RequireImage {
		for name := range options.Environment {
			if runtimeControlVariable(name) && !strings.EqualFold(name, "PATH") {
				return nil, fmt.Errorf("OCI runner environment cannot override runtime control variable %q", name)
			}
		}
	}
	if err := validateOptions(options); err != nil {
		return nil, err
	}
	if options.FailureShellWait > 0 && options.FailureShell == "" {
		options.FailureShell = "/bin/sh"
	}
	if options.FailureShell != "" && (options.FailureShellWait > 0 || options.KeepAttachedShell) {
		if err := liveattach.ValidateShellForBackend(options.FailureShell, "oci"); err != nil {
			return nil, err
		}
	}
	return &Backend{
		onFailureShell: options.OnFailureShell,
		attach:         options.Attach, failureShell: options.FailureShell, failureShellWait: options.FailureShellWait,
		keepAttachedShell: options.KeepAttachedShell,
		local:             local, workspace: workspace, runtime: options.Runtime,
		environment:  cloneEnvironment(options.Environment),
		runtimeEnv:   cloneEnvironment(options.RuntimeEnvironment),
		offline:      options.Offline,
		requireImage: options.RequireImage, defaultImage: options.DefaultImage,
		platform: options.Platform, privileged: options.Privileged,
		mounts:  append([]Mount(nil), options.Mounts...),
		devices: append([]Device(nil), options.Devices...),
		limits:  options.Limits, serviceLimits: options.ServiceLimits,
		security: append([]string(nil), options.SecurityOptions...),
		relabel:  selinuxEnabled() && !labelDisabled(options.SecurityOptions),
	}, nil
}

// selinuxEnabled reports whether the host enforces SELinux labels, which
// deny containers access to unlabeled bind mounts. Permissive hosts are not
// relabeled.
var selinuxEnabled = func() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	data, err := os.ReadFile("/sys/fs/selinux/enforce")
	return err == nil && strings.TrimSpace(string(data)) == "1"
}

// relabelRefused reports whether container runtimes refuse to relabel
// directory, mirroring the system paths and home directory they protect.
func relabelRefused(directory string) bool {
	switch filepath.Clean(directory) {
	case "/", "/bin", "/boot", "/dev", "/etc", "/home", "/lib", "/lib64", "/media", "/opt",
		"/proc", "/root", "/run", "/sbin", "/srv", "/sys", "/tmp", "/usr", "/var":
		return true
	}
	home, err := os.UserHomeDir()
	return err == nil && home != "" && filepath.Clean(home) == filepath.Clean(directory)
}

func labelDisabled(options []string) bool {
	for _, option := range options {
		if option == "label=disable" || option == "label:disable" {
			return true
		}
	}
	return false
}

// workspaceMount binds workspace at /workspace, relabeled for SELinux when
// needed. --mount cannot relabel with Docker, so the --volume form is used;
// it cannot express a source containing a colon.
func (backend *Backend) workspaceMount(workspace string) []string {
	if backend.relabel && !strings.Contains(workspace, ":") {
		return []string{"--volume", workspace + ":" + containerWorkspace + ":z"}
	}
	return []string{"--mount", "type=bind,source=" + workspace + ",target=" + containerWorkspace}
}

func (backend *Backend) appendSecurity(args []string) []string {
	for _, option := range backend.security {
		args = append(args, "--security-opt", option)
	}
	return args
}

func validateOptions(options Options) error {
	if strings.ContainsAny(options.Runtime, "\x00\r\n") ||
		strings.TrimSpace(options.Runtime) != options.Runtime {
		return errors.New("OCI runtime must not contain controls or surrounding whitespace")
	}
	if options.RequireImage && options.Runtime != "" && !filepath.IsAbs(options.Runtime) &&
		strings.ContainsAny(options.Runtime, `/\`) {
		return errors.New("OCI runner runtime must be an executable name or absolute path")
	}
	if options.DefaultImage != "" && (!options.RequireImage ||
		strings.TrimSpace(options.DefaultImage) != options.DefaultImage ||
		strings.HasPrefix(options.DefaultImage, "-") || strings.ContainsAny(options.DefaultImage, "\x00\r\n\t ")) {
		return errors.New("default image requires an explicit OCI runner and a valid image name")
	}
	if !options.RequireImage && (options.Platform != "" || options.Privileged ||
		len(options.Mounts) != 0 || len(options.Devices) != 0 ||
		options.Limits != (Limits{}) || options.ServiceLimits != (Limits{})) {
		return errors.New("OCI runner options require image-only execution")
	}
	for _, option := range options.SecurityOptions {
		if option == "" || strings.TrimSpace(option) != option || strings.HasPrefix(option, "-") ||
			strings.ContainsAny(option, "\x00\r\n") {
			return fmt.Errorf("invalid OCI security option %q", option)
		}
	}
	if options.Platform != "" {
		parts := strings.Split(options.Platform, "/")
		if len(parts) < 2 || len(parts) > 3 {
			return errors.New("OCI platform must have the form os/architecture[/variant]")
		}
		for _, part := range parts {
			if part == "" || strings.HasPrefix(part, "-") || strings.ContainsAny(part, "\x00\r\n\t ,") {
				return errors.New("OCI platform must have the form os/architecture[/variant]")
			}
		}
	}
	for _, limits := range []Limits{options.Limits, options.ServiceLimits} {
		if limits.MilliCPU < 0 || limits.MemoryBytes < 0 {
			return errors.New("OCI limits must not be negative")
		}
	}
	targets := make(map[string]bool)
	for _, mount := range options.Mounts {
		if !filepath.IsAbs(mount.Source) || !path.IsAbs(mount.Target) ||
			strings.ContainsAny(mount.Source+mount.Target, "\x00\r\n,") ||
			path.Clean(mount.Target) == containerWorkspace {
			return errors.New("OCI mounts require absolute paths without commas or controls and must not replace /workspace")
		}
		target := path.Clean(mount.Target)
		if targets[target] {
			return fmt.Errorf("duplicate OCI mount target %q", target)
		}
		targets[target] = true
	}
	for _, device := range options.Devices {
		if !filepath.IsAbs(device.Source) || !path.IsAbs(device.Target) ||
			strings.ContainsAny(device.Source+device.Target, "\x00\r\n:") {
			return errors.New("OCI devices require absolute paths without colons or controls")
		}
		seen := make(map[rune]bool)
		for _, permission := range device.Permissions {
			if !strings.ContainsRune("rwm", permission) || seen[permission] {
				return errors.New("OCI device permissions must contain unique r, w or m characters")
			}
			seen[permission] = true
		}
		if device.Permissions == "" {
			return errors.New("OCI device permissions must not be empty")
		}
		if targets[path.Clean(device.Target)] {
			return fmt.Errorf("duplicate OCI mount or device target %q", device.Target)
		}
		targets[path.Clean(device.Target)] = true
	}
	return nil
}

func (backend *Backend) imageJob(job workflow.Job) workflow.Job {
	if job.Action.Image == "" && backend.defaultImage != "" {
		job.Action.Image = backend.defaultImage
	}
	return job
}

// Check validates a job against the configured workspace.
func (backend *Backend) Check(ctx context.Context, job workflow.Job) ([]workflow.Diagnostic, error) {
	job = backend.imageJob(job)
	if job.Action.Image == "" {
		if backend.requireImage {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return []workflow.Diagnostic{{
				Severity: workflow.SeverityError, Code: "oci.image.required",
				Message: "OCI runners require a job image or configured default image", JobID: job.ID,
			}}, nil
		}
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
	if backend.requireImage && (strings.HasPrefix(job.Action.Image, "-") || strings.ContainsAny(job.Action.Image, "\t ")) {
		add("oci.image.invalid", "container image name must not contain whitespace or start with a dash")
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
			if !backend.requireImage && runtimeControlVariable(name) {
				add("oci.services.environment", fmt.Sprintf("service %d cannot override OCI runtime variable %q; set it at job level", index+1, name))
				break
			}
		}
	}
	diagnostics = append(diagnostics, serviceOptionDiagnostics(job)...)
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

func (backend *Backend) Execute(ctx context.Context, invocation engine.JobInvocation, output engine.JobOutput) (result engine.JobResult, resultErr error) {
	job := backend.imageJob(invocation.Job)
	if job.Action.Image == "" {
		if backend.requireImage {
			return engine.JobResult{}, errors.New("OCI runners require a job image or configured default image")
		}
		if len(job.Services) > 0 {
			if err := ctx.Err(); err != nil {
				return engine.JobResult{}, fmt.Errorf("run OCI job: %w", err)
			}
			return engine.JobResult{}, errors.New("service containers require a job image")
		}
		return backend.local.Execute(ctx, invocation, output)
	}
	started := false
	defer func() {
		if !started && resultErr != nil && !errors.Is(resultErr, context.Canceled) && !errors.Is(resultErr, context.DeadlineExceeded) {
			resultErr = errors.Join(engine.ErrExecutionNotStarted, resultErr)
		}
	}()
	workspace := backend.workspace
	if invocation.Workspace != "" {
		workspace = invocation.Workspace
	}
	if backend.relabel && relabelRefused(workspace) {
		return engine.JobResult{}, fmt.Errorf("SELinux relabeling of workspace %q is refused by container runtimes; "+
			"use an isolated workspace, a project subdirectory, or --security-opt label=disable", workspace)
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
	runtimePath, err = filepath.Abs(runtimePath)
	if err != nil {
		return engine.JobResult{}, fmt.Errorf("resolve OCI runtime path: %w", err)
	}
	runtimePath, err = filepath.EvalSymlinks(runtimePath)
	if err != nil {
		return engine.JobResult{}, fmt.Errorf("resolve OCI runtime executable: %w", err)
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
		setForwarded(forwarded, key)
	}
	if err := secretfiles.Validate(invocation.SecretFilePaths, job.SecretFiles); err != nil {
		return engine.JobResult{}, fmt.Errorf("prepare file-backed secrets: %w", err)
	}
	var secretMounts []Mount
	secretEnvironment := make(map[string]string, len(invocation.Secrets))
	for key, value := range invocation.Secrets {
		if containsSecretFile(job.SecretFiles, key) {
			return engine.JobResult{}, fmt.Errorf("file-backed secret %q was also passed as an environment value", key)
		}
		if (backend.requireImage || len(job.Services) > 0) && runtimeControlVariable(key) {
			return engine.JobResult{}, fmt.Errorf("job cannot bind a secret to OCI runtime variable %q", key)
		}
		revealed := string(value.Reveal())
		setEnvironment(environment, key, revealed)
		setEnvironment(secretEnvironment, key, revealed)
		setForwarded(forwarded, key)
	}
	for _, key := range job.SecretFiles {
		if (backend.requireImage || len(job.Services) > 0) && runtimeControlVariable(key) {
			return engine.JobResult{}, fmt.Errorf("job cannot bind a secret to OCI runtime variable %q", key)
		}
		hostFile := invocation.SecretFilePaths[key]
		if strings.ContainsRune(hostFile, ',') {
			return engine.JobResult{}, fmt.Errorf("file-backed secret %q has a comma in its OCI mount path", key)
		}
		if err := os.Chmod(hostFile, 0o444); err != nil {
			return engine.JobResult{}, fmt.Errorf("prepare file-backed secret %q for OCI: %w", key, err)
		}
		containerFile := path.Join("/", "nod-secret-"+filepath.Base(filepath.Dir(hostFile))+"-"+key)
		secretMounts = append(secretMounts, Mount{Source: hostFile, Target: containerFile, ReadOnly: true})
		setEnvironment(environment, key, containerFile)
		setForwarded(forwarded, key)
	}
	if err := validateEnvironment(environment); err != nil {
		return engine.JobResult{}, fmt.Errorf("invalid OCI job environment: %w", err)
	}
	clientEnvironment := backend.jobClientEnvironment(environment)
	if backend.requireImage {
		for key, value := range secretEnvironment {
			setEnvironment(clientEnvironment, key, value)
		}
	}
	runtimeEnvironment := environmentList(clientEnvironment)
	if invocation.RecordContainerRuntime != nil {
		runtimeContext := cloneEnvironment(backend.runtimeEnv)
		if _, ok := lookupEnvironment(runtimeContext, "PATH"); !ok {
			if path, ok := lookupEnvironment(backend.environment, "PATH"); ok {
				runtimeContext["PATH"] = path
			}
		}
		contextUnknown := len(clientEnvironment) != len(runtimeContext)
		for name, value := range clientEnvironment {
			recorded, ok := lookupEnvironment(runtimeContext, name)
			if !ok || recorded != value {
				contextUnknown = true
				break
			}
		}
		record := engine.ContainerRuntime{Path: runtimePath, Environment: runtimeContext, ContextUnknown: contextUnknown}
		if err := invocation.RecordContainerRuntime(record); err != nil {
			return engine.JobResult{}, fmt.Errorf("record OCI runtime for cleanup: %w", err)
		}
	}
	variables := containerEnvironmentArguments(environment, forwarded, secretEnvironment, backend.requireImage)

	runContext := ctx
	cancel := func() {}
	if job.Action.Timeout > 0 {
		runContext, cancel = context.WithTimeout(ctx, job.Action.Timeout)
	}
	defer cancel()
	var debug *failureShell
	if shell := backend.wrapperShell(job.Action); backend.attach != nil && shell != "" {
		debug, err = newFailureShell(shell, backend.failureShellWait)
		if err != nil {
			return engine.JobResult{}, fmt.Errorf("prepare OCI shell wrapper: %w", err)
		}
		defer func() { resultErr = errors.Join(resultErr, debug.close()) }()
	}
	var resources serviceResources
	var shellAttached atomic.Bool
	defer func() {
		if cancelRead := readMissingServiceLogs(runContext, runtimePath, resources, resultErr != nil || result.ExitCode != 0 || result.FailureKind != ""); cancelRead != nil {
			defer cancelRead()
		}
		if err := backend.cleanup(runtimePath, name, job.Action.Image, workspace, invocation.Workspace != "", runtimeEnvironment, resources, shellAttached.Load()); err != nil {
			if errors.Is(resultErr, context.Canceled) || errors.Is(resultErr, context.DeadlineExceeded) {
				resultErr = fmt.Errorf("OCI job interrupted (%v); cleanup: %w", resultErr, err)
			} else {
				resultErr = errors.Join(resultErr, err)
			}
		}
		stopServiceLogs(resources)
		if len(resources.logs) > 0 {
			flush := func() { writeServiceLogs(resources, diagnosticOutput(output)) }
			if invocation.DeferDiagnostics != nil {
				invocation.DeferDiagnostics(flush)
			} else {
				flush()
			}
		}
	}()
	started = true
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

	args := backend.containerArguments(job, container{
		name: name, runID: invocation.Identity.RunID, workspace: workspace, directory: containerDirectory, network: resources.network,
		secretMounts: secretMounts, failureShell: debug,
	}, variables)

	command := exec.CommandContext(runContext, runtimePath, args...)
	configureRunCommand(command)
	command.Env = runtimeEnvironment
	command.Stdout = output.Stdout
	command.Stderr = output.Stderr
	if debug != nil {
		command.Stdin = debug.input
	}
	runErr := backend.runAttachable(runContext, command, runtimePath, runtimeEnvironment, name, containerDirectory, invocation.Identity, &shellAttached, debug, output.Stderr)
	if err := runErr; err != nil {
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
	name         string
	runID        string
	workspace    string
	directory    string
	network      string
	secretMounts []Mount
	failureShell *failureShell
}

func (backend *Backend) containerArguments(job workflow.Job, target container, variables []string) []string {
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
	args = append(args, backend.workspaceMount(target.workspace)...)
	args = append(args, "--workdir", target.directory)
	if backend.offline {
		args = append(args, "--pull=never")
	}
	if backend.platform != "" {
		args = append(args, "--platform", backend.platform)
	}
	if backend.privileged {
		args = append(args, "--privileged")
	}
	args = backend.appendSecurity(args)
	args = appendLimits(args, backend.limits)
	for _, mount := range backend.mounts {
		value := "type=bind,source=" + mount.Source + ",target=" + mount.Target
		if mount.ReadOnly {
			value += ",readonly"
		}
		args = append(args, "--mount", value)
	}
	for _, mount := range target.secretMounts {
		if backend.relabel && !strings.Contains(mount.Source, ":") {
			args = append(args, "--volume", mount.Source+":"+mount.Target+":ro,z")
			continue
		}
		args = append(args, "--mount", "type=bind,source="+mount.Source+",target="+mount.Target+",readonly")
	}
	for _, device := range backend.devices {
		args = append(args, "--device", device.Source+":"+device.Target+":"+device.Permissions)
	}
	for _, name := range variables {
		args = append(args, "--env", name)
	}
	command := append([]string{job.Action.Path}, job.Action.Args...)
	if len(entrypoint) > 0 {
		command = append([]string(nil), entrypoint...)
		if shellEntrypoint(entrypoint[0]) {
			if len(entrypoint) == 1 || entrypoint[len(entrypoint)-1] != "-c" {
				command = append(command, "-c")
			}
			command = append(command, shellCommand(job.Action))
		} else {
			command = append(command, job.Action.Path)
			command = append(command, job.Action.Args...)
		}
	}
	if target.failureShell != nil {
		if command[0] == "" {
			// An empty Docker entrypoint resets the image's configured
			// entrypoint. The wrapper already did so.
			command = command[1:]
		}
		return target.failureShell.arguments(args, command, job.Action.Image, backend.relabel, backend.keepAttachedShell)
	}
	args = append(args, "--entrypoint", command[0], job.Action.Image)
	return append(args, command[1:]...)
}

func containsSecretFile(names []string, name string) bool {
	for _, candidate := range names {
		if candidate == name {
			return true
		}
	}
	return false
}

func appendLimits(args []string, limits Limits) []string {
	if limits.MilliCPU > 0 {
		cpus := strconv.FormatInt(limits.MilliCPU/1000, 10)
		if fraction := limits.MilliCPU % 1000; fraction != 0 {
			cpus += "." + strings.TrimRight(fmt.Sprintf("%03d", fraction), "0")
		}
		args = append(args, "--cpus", cpus)
	}
	if limits.MemoryBytes > 0 {
		args = append(args, "--memory", strconv.FormatInt(limits.MemoryBytes, 10))
	}
	return args
}

func shellEntrypoint(name string) bool {
	switch path.Base(name) {
	case "sh", "bash", "dash", "ash", "ksh", "zsh":
		return true
	default:
		return false
	}
}

// Default retention reuses a shell the job already needs, so starting a
// shell-free image does not gain a dependency on /bin/sh.
func (backend *Backend) wrapperShell(command workflow.Command) string {
	if backend.failureShellWait == 0 && !backend.keepAttachedShell {
		return ""
	}
	if backend.failureShell != "" {
		return backend.failureShell
	}
	name := command.Path
	entrypoint := command.ImageEntrypoint
	if len(entrypoint) > 0 && entrypoint[0] == "" {
		entrypoint = entrypoint[1:]
	}
	if len(entrypoint) > 0 {
		name = entrypoint[0]
	}
	if shellEntrypoint(name) {
		return name
	}
	return ""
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
	path, ok := lookupEnvironment(backend.runtimeEnv, "PATH")
	if !ok {
		path, _ = lookupEnvironment(backend.environment, "PATH")
	}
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

func setForwarded(forwarded map[string]bool, name string) {
	if runtime.GOOS == "windows" {
		for existing := range forwarded {
			if strings.EqualFold(existing, name) {
				delete(forwarded, existing)
			}
		}
	}
	forwarded[name] = true
}

func cloneEnvironment(environment map[string]string) map[string]string {
	copy := make(map[string]string, len(environment))
	for key, value := range environment {
		copy[key] = value
	}
	return copy
}

func (backend *Backend) clientEnvironment(environment map[string]string) map[string]string {
	client := cloneEnvironment(environment)
	for name, value := range backend.runtimeEnv {
		setEnvironment(client, name, value)
	}
	return client
}

func (backend *Backend) jobClientEnvironment(environment map[string]string) map[string]string {
	if backend.requireImage {
		return backend.clientEnvironment(backend.environment)
	}
	return backend.clientEnvironment(environment)
}

func containerEnvironmentArguments(environment map[string]string, forwarded map[string]bool, secrets map[string]string, explicit bool) []string {
	names := make([]string, 0, len(forwarded))
	for name := range forwarded {
		names = append(names, name)
	}
	sort.Strings(names)
	for index, name := range names {
		if _, secret := lookupEnvironment(secrets, name); explicit && !secret {
			value, _ := lookupEnvironment(environment, name)
			names[index] = name + "=" + value
		}
	}
	return names
}

func runtimeContextVariable(name string) bool {
	switch strings.ToUpper(name) {
	case "PATH", "HOME", "TMPDIR", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME":
		return true
	default:
		return false
	}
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
