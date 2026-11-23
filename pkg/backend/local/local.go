package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/liveattach"
	"github.com/azinke/nodra/pkg/secretfiles"
	"github.com/azinke/nodra/pkg/workflow"
)

const (
	defaultGracePeriod = 2 * time.Second
	timeoutExitCode    = 124
)

// Options configures the local process backend.
type Options struct {
	// Attach publishes active attempts for same-user live shells. Nil disables it.
	Attach *liveattach.Server
	// KeepAttachedShell preserves existing attachments after the command exits.
	KeepAttachedShell bool
	FailureShellWait  time.Duration
	OnFailureShell    func(context.Context, engine.JobIdentity)
	Workspace         string
	Environment       map[string]string
	GracePeriod       time.Duration
	// Isolated declares that jobs run in per-attempt copies of Workspace, so
	// Check rejects command directories outside it.
	Isolated bool
	// RejectImages prevents an explicitly selected shell runner from silently
	// executing an image-backed job on the host.
	RejectImages bool
}

// Backend executes workflow commands in isolated process groups.
type Backend struct {
	attach            *liveattach.Server
	keepAttachedShell bool
	failureShellWait  time.Duration
	onFailureShell    func(context.Context, engine.JobIdentity)
	workspace         string
	environment       map[string]string
	gracePeriod       time.Duration
	isolated          bool
	rejectImages      bool
}

var _ engine.Backend = (*Backend)(nil)

func (*Backend) SupportsSecretFiles() bool { return secretfiles.PlatformSupported() }

// New constructs a backend and snapshots its configuration.
func New(options Options) (*Backend, error) {
	if err := platformSupportError(); err != nil {
		return nil, err
	}
	grace := options.GracePeriod
	if grace == 0 {
		grace = defaultGracePeriod
	}
	if grace < 0 {
		return nil, errors.New("grace period must not be negative")
	}
	workspace := options.Workspace
	if workspace == "" {
		workspace = "."
	}
	if message := validateEnvironment(options.Environment); message != "" {
		return nil, fmt.Errorf("invalid environment: %s", message)
	}
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace: %w", err)
	}
	return &Backend{
		attach:            options.Attach,
		keepAttachedShell: options.KeepAttachedShell,
		failureShellWait:  options.FailureShellWait,
		onFailureShell:    options.OnFailureShell,
		workspace:         workspace,
		environment:       cloneEnvironment(options.Environment),
		gracePeriod:       grace,
		isolated:          options.Isolated,
		rejectImages:      options.RejectImages,
	}, nil
}

// Check validates a job without starting its command, against the
// configured workspace.
func (backend *Backend) Check(ctx context.Context, job workflow.Job) ([]workflow.Diagnostic, error) {
	diagnostics, _, _, err := backend.check(ctx, job, backend.workspace, backend.isolated)
	return diagnostics, err
}

// check validates job with its command bound to workspace. A contained
// command directory must stay inside workspace.
func (backend *Backend) check(ctx context.Context, job workflow.Job, workspace string, contained bool) ([]workflow.Diagnostic, string, map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", nil, err
	}
	diagnostics := make([]workflow.Diagnostic, 0)
	addDiagnostic := func(code, message string) {
		diagnostics = append(diagnostics, workflow.Diagnostic{
			Severity: workflow.SeverityError,
			Code:     code,
			Message:  message,
			JobID:    job.ID,
		})
	}

	if job.Action.Timeout < 0 {
		addDiagnostic("local.command.timeout", "command timeout must not be negative")
	}
	if backend.rejectImages && job.Action.Image != "" {
		addDiagnostic("local.image.unsupported", "image-backed jobs require an OCI runner")
	}
	if len(job.Action.ImageEntrypoint) > 0 {
		addDiagnostic("local.image.entrypoint", "image entrypoint requires an OCI container backend")
	}
	if options := job.Action.ImageOptions; options != nil {
		addDiagnostic("local.image.options", "image options require an OCI container backend")
	}
	if len(job.Services) > 0 {
		addDiagnostic("local.services.unsupported", "service containers require an OCI container backend")
	}
	if strings.TrimSpace(job.Action.Path) == "" || strings.IndexByte(job.Action.Path, 0) >= 0 {
		addDiagnostic("local.command.path", "command path must be non-empty and contain no NUL bytes")
	}
	if strings.IndexByte(job.Action.Dir, 0) >= 0 {
		addDiagnostic("local.command.directory", "command directory must not contain NUL bytes")
	}
	for _, arg := range job.Action.Args {
		if strings.IndexByte(arg, 0) >= 0 {
			addDiagnostic("local.command.argument", "command arguments must not contain NUL bytes")
			break
		}
	}

	job.Action = workflow.BindWorkspace(job.Action, workspace)
	workDir, err := CommandDirectory(workspace, job.Action.Dir, contained)
	if err != nil {
		addDiagnostic("local.command.directory", err.Error())
	} else if info, err := os.Stat(workDir); err != nil {
		addDiagnostic("local.command.directory", fmt.Sprintf("cannot access command directory %q: %v", workDir, err))
	} else if !info.IsDir() {
		addDiagnostic("local.command.directory", fmt.Sprintf("command directory %q is not a directory", workDir))
	}

	if message := validateEnvironment(job.Action.Env); message != "" {
		addDiagnostic("local.environment.invalid", message)
	}
	environment := mergeEnvironment(backend.environment, job.Action.Env)
	commandPath := ""
	if strings.TrimSpace(job.Action.Path) != "" && strings.IndexByte(job.Action.Path, 0) < 0 {
		path, err := findExecutable(job.Action.Path, environment, workDir)
		switch {
		case err != nil:
			addDiagnostic("local.command.lookup", fmt.Sprintf("cannot resolve command %q: %v", job.Action.Path, err))
		case path == "":
			addDiagnostic("local.command.not_executable", fmt.Sprintf("command %q is not an executable file", job.Action.Path))
		default:
			commandPath = path
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, "", nil, err
	}
	return diagnostics, commandPath, environment, nil
}

// Execute revalidates the action before starting it.
func (backend *Backend) Execute(ctx context.Context, invocation engine.JobInvocation, output engine.JobOutput) (engine.JobResult, error) {
	workspace, contained := backend.workspace, invocation.Workspace != ""
	if contained {
		workspace = invocation.Workspace
	}
	job := invocation.Job
	job.Action = workflow.BindWorkspace(job.Action, workspace)
	diagnostics, commandPath, environment, err := backend.check(ctx, job, workspace, contained)
	if err != nil {
		return engine.JobResult{}, fmt.Errorf("check local command: %w", err)
	}
	if len(diagnostics) != 0 {
		return engine.JobResult{}, fmt.Errorf("invalid local command: %s", diagnostics[0].Message)
	}
	if err := ctx.Err(); err != nil {
		return engine.JobResult{}, fmt.Errorf("run local command: %w", err)
	}
	if err := secretfiles.Validate(invocation.SecretFilePaths, job.SecretFiles); err != nil {
		return engine.JobResult{}, fmt.Errorf("prepare file-backed secrets: %w", err)
	}
	fileDestinations := make(map[string]bool, len(job.SecretFiles))
	for _, name := range job.SecretFiles {
		fileDestinations[name] = true
	}
	secretEnvironment := make(map[string]string, len(invocation.Secrets)+len(fileDestinations))
	for name, value := range invocation.Secrets {
		if fileDestinations[name] {
			return engine.JobResult{}, fmt.Errorf("file-backed secret %q was also passed as an environment value", name)
		}
		secretEnvironment[name] = string(value.Reveal())
	}
	for _, name := range job.SecretFiles {
		secretEnvironment[name] = invocation.SecretFilePaths[name]
	}
	if message := validateEnvironment(secretEnvironment); message != "" {
		return engine.JobResult{}, errors.New("invalid secret environment binding (names must be valid and values must not contain NUL)")
	}
	environment = mergeEnvironment(environment, secretEnvironment)
	if output.Stdout == nil {
		output.Stdout = io.Discard
	}
	if output.Stderr == nil {
		output.Stderr = io.Discard
	}

	runContext := ctx
	cancel := func() {}
	if job.Action.Timeout > 0 {
		runContext, cancel = context.WithTimeoutCause(ctx, job.Action.Timeout, errActionTimeout)
	}
	defer cancel()

	workDir, err := CommandDirectory(workspace, job.Action.Dir, contained)
	if err != nil {
		return engine.JobResult{}, err
	}
	attach := func(ctx context.Context, shell string, stdin io.Reader, stdout, stderr io.Writer) error {
		pipeInput := liveattach.NonTerminalInput(ctx)
		var args []string
		if !pipeInput {
			args = []string{"-i"}
		}
		return runAttachedCommand(ctx, shell, args, workDir, environmentList(environment), stdin, stdout, stderr, pipeInput)
	}
	var onStart func() *liveattach.Registration
	if backend.attach != nil {
		onStart = func() *liveattach.Registration {
			// The server reports registration failures separately so an
			// unavailable attachment never stops the foreground command.
			attachment, _ := backend.attach.RegisterRetainable(runContext, invocation.Identity, "local", attach)
			return attachment
		}
	}
	exitCode, interrupted, retainedShell, runErr := runProcessAttached(runContext, commandPath, job.Action.Args, workDir, environmentList(environment), output,
		backend.gracePeriod, onStart, backend.keepAttachedShell, backend.failureShellWait)
	if interrupted {
		// The first cancellation decides the outcome: a caller cancellation
		// arriving during timeout cleanup does not turn the timeout into a
		// cancellation, and vice versa.
		timedOut := errors.Is(context.Cause(runContext), errActionTimeout)
		if runErr != nil {
			// Cleanup failures are infrastructure errors. The context error is
			// mentioned but not wrapped, so callers cannot mistake them for a
			// plain cancellation and drop them.
			cause, result := "timeout", engine.JobResult{ExitCode: timeoutExitCode, FailureKind: workflow.FailureJobTimeout}
			if !timedOut {
				cause, result = ctx.Err().Error(), engine.JobResult{}
			}
			return result, fmt.Errorf("run local command (interrupted by %s): %w", cause, shieldContextErrors(runErr))
		}
		if !timedOut {
			return engine.JobResult{}, fmt.Errorf("run local command: %w", ctx.Err())
		}
		return engine.JobResult{ExitCode: timeoutExitCode, FailureKind: workflow.FailureJobTimeout}, nil
	}
	if runErr != nil {
		// The foreground exit code is kept, but cleanup and output failures
		// are infrastructure errors and never reported as a normal result.
		return engine.JobResult{ExitCode: exitCode}, fmt.Errorf("run local command: %w", shieldContextErrors(runErr))
	}
	if exitCode != 0 && !retainedShell && backend.attach != nil && backend.failureShellWait > 0 && ctx.Err() == nil {
		if err := waitForFailureShell(runContext, backend.attach, invocation.Identity, attach, backend.failureShellWait, output.Stderr, backend.onFailureShell); err != nil {
			return engine.JobResult{ExitCode: exitCode}, fmt.Errorf("close failure shell: %w", errors.Join(engine.ErrWorkspaceBusy, err))
		}
	}
	return engine.JobResult{ExitCode: exitCode}, nil
}

// errActionTimeout marks the action deadline as the cause of interruption.
var errActionTimeout = errors.New("action timeout")

// CommandDirectory resolves a command directory against workspace. When
// contained is set, the directory must lexically stay inside workspace.
func CommandDirectory(workspace, dir string, contained bool) (string, error) {
	resolved := filepath.Clean(dir)
	if dir == "" {
		resolved = workspace
	} else if !filepath.IsAbs(dir) {
		resolved = filepath.Join(workspace, dir)
	}
	if contained {
		relative, err := filepath.Rel(workspace, resolved)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("command directory %q is outside the job workspace", dir)
		}
	}
	return resolved, nil
}

func cloneEnvironment(environment map[string]string) map[string]string {
	cloned := make(map[string]string, len(environment))
	for key, value := range environment {
		cloned[key] = value
	}
	return cloned
}

// caseInsensitiveEnvironment selects Windows environment semantics, where
// variable names compare case-insensitively. It is a variable so those
// semantics can be tested on every platform.
var caseInsensitiveEnvironment = runtime.GOOS == "windows"

// environmentKey returns the canonical form used to compare variable names.
func environmentKey(name string) string {
	if caseInsensitiveEnvironment {
		return strings.ToUpper(name)
	}
	return name
}

// lookupEnvironment finds a variable using platform name comparison, for
// example PATH or PATHEXT when Windows spells them Path or PathExt.
func lookupEnvironment(environment map[string]string, name string) (string, bool) {
	if value, ok := environment[name]; ok {
		return value, true
	}
	key := environmentKey(name)
	for candidate, value := range environment {
		if environmentKey(candidate) == key {
			return value, true
		}
	}
	return "", false
}

// mergeEnvironment overlays overrides on base. An override replaces any base
// variable with the same canonical name, and its spelling is kept. Both maps
// must already be valid, so neither contains canonical duplicates.
func mergeEnvironment(base, overrides map[string]string) map[string]string {
	merged := cloneEnvironment(base)
	for name, value := range overrides {
		key := environmentKey(name)
		for existing := range merged {
			if existing != name && environmentKey(existing) == key {
				delete(merged, existing)
			}
		}
		merged[name] = value
	}
	return merged
}

// validateEnvironment checks one source map. Names must be non-empty and free
// of NUL and '='. On Windows a leading '=' is allowed (for example "=C:"),
// and names differing only by case are ambiguous and rejected.
func validateEnvironment(environment map[string]string) string {
	names := make([]string, 0, len(environment))
	for name := range environment {
		names = append(names, name)
	}
	sort.Strings(names)
	seen := make(map[string]string, len(names))
	for _, name := range names {
		rest := name
		if caseInsensitiveEnvironment && strings.HasPrefix(rest, "=") {
			rest = rest[1:]
		}
		if rest == "" || strings.ContainsAny(rest, "=\x00") {
			return fmt.Sprintf("environment variable name %q is invalid", name)
		}
		if strings.IndexByte(environment[name], 0) >= 0 {
			return fmt.Sprintf("environment variable %q contains a NUL byte", name)
		}
		key := environmentKey(name)
		if previous, ok := seen[key]; ok {
			return fmt.Sprintf("environment variables %q and %q differ only by case", previous, name)
		}
		seen[key] = name
	}
	return ""
}

func environmentList(environment map[string]string) []string {
	keys := make([]string, 0, len(environment))
	for key := range environment {
		keys = append(keys, key)
	}
	// Windows expects the block sorted case-insensitively; elsewhere the
	// canonical key is the name itself.
	sort.Slice(keys, func(i, j int) bool {
		left, right := environmentKey(keys[i]), environmentKey(keys[j])
		if left != right {
			return left < right
		}
		return keys[i] < keys[j]
	})
	values := make([]string, 0, len(environment))
	for _, key := range keys {
		values = append(values, key+"="+environment[key])
	}
	return values
}

// shieldContextErrors hides context.Canceled and context.DeadlineExceeded
// identities inside an infrastructure error (for example returned by a caller
// writer), so callers cannot mistake the failure for a plain cancellation.
// Other identities, such as exec.ErrWaitDelay, remain visible.
func shieldContextErrors(err error) error {
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return contextShieldedError{err}
}

type contextShieldedError struct{ err error }

func (e contextShieldedError) Error() string { return e.err.Error() }

func (e contextShieldedError) Is(target error) bool {
	if target == context.Canceled || target == context.DeadlineExceeded {
		return false
	}
	return errors.Is(e.err, target)
}
