package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/azinke/nodra/pkg/secretfiles"
	"github.com/azinke/nodra/pkg/workflow"
)

// SourcePreparer materializes sources after the engine has run pre-source hooks
// in an empty attempt workspace, before restoring caches and artifacts.
type SourcePreparer interface {
	PrepareSources(context.Context, JobInvocation, JobOutput) error
}

// DeploymentProvider owns environment operations, not just display metadata.
// Implementations must be safe for concurrent calls and pair successful starts
// with Finish, including when execution is canceled.
type DeploymentProvider interface {
	Start(context.Context, Deployment) (string, error)
	Finish(context.Context, string, JobResult) error
}

// TimedDeploymentProvider manages the expiration of deployed environments.
type TimedDeploymentProvider interface {
	DeploymentProvider
	SupportsEnvironmentTimers() bool
}

type Deployment struct {
	Identity         JobIdentity
	Scope            string
	WorkflowName     string
	WorkflowIdentity string
	Environment      workflow.Environment
}

type RunnerProfile struct {
	Backend      string        `json:"backend" yaml:"backend"`
	Tags         []string      `json:"tags,omitempty" yaml:"tags,omitempty"`
	RunUntagged  bool          `json:"run_untagged" yaml:"run_untagged"`
	Concurrency  int           `json:"concurrency" yaml:"concurrency"`
	QueueLimit   int           `json:"queue_limit" yaml:"queue_limit"`
	QueueTimeout time.Duration `json:"queue_timeout_ns" yaml:"queue_timeout"`
	// Empty Workflows is unrestricted and is appropriate only for trusted local configuration.
	Workflows []string `json:"workflows,omitempty" yaml:"workflows,omitempty"`
}

// RunnerAllocator reserves externally shared resources for an attempt. A nil
// lease with available=true means that the runner needs no external resources.
// Implementations must be safe for concurrent calls. When available=false and
// err=nil, no reservation may be left behind. An error after an uncertain
// publication must identify any reservation that needs inspection.
type RunnerAllocator interface {
	TryAcquire(context.Context, string, JobIdentity) (lease RunnerLease, available bool, err error)
}

// RunnerLease is held until execution and cleanup finish. Quarantine retains
// the reservation when cleanup could not be confirmed.
type RunnerLease interface {
	ID() string
	Release(context.Context) error
	Quarantine() error
}

type runnerState struct {
	profile RunnerProfile
	slots   chan struct{}
	tags    map[string]bool
	waiting int
}

func (e *engine) acquireRunnerWithSlot(ctx context.Context, candidates []string, identity JobIdentity, root *rootExecution, reserve func() func(), probed func()) (string, func(bool) error, error) {
	if e.runnerParent != nil {
		return e.runnerParent.acquireRunnerWithSlot(ctx, candidates, identity, root, reserve, probed)
	}
	e.runnerMu.Lock()
	try := func() (string, RunnerLease, bool, error) {
		var releaseSlot func()
		if reserve != nil {
			releaseSlot = reserve()
			if releaseSlot == nil {
				return "", nil, true, nil
			}
		}
		admitted := false
		defer func() {
			if !admitted && releaseSlot != nil {
				releaseSlot()
			}
		}()
		if root != nil {
			select {
			case root.slots <- struct{}{}:
			default:
				return "", nil, true, nil
			}
		}
		for _, name := range candidates {
			select {
			case e.runners[name].slots <- struct{}{}:
				var lease RunnerLease
				if e.allocator != nil {
					var available bool
					var err error
					lease, available, err = e.allocator.TryAcquire(ctx, name, identity)
					if err != nil || !available {
						<-e.runners[name].slots
						if err != nil {
							if root != nil {
								<-root.slots
							}
							return "", nil, false, err
						}
						continue
					}
				}
				admitted = true
				return name, lease, false, nil
			default:
			}
		}
		if root != nil {
			<-root.slots
		}
		return "", nil, false, nil
	}
	release := func(name string, lease RunnerLease) func(bool) error {
		return func(quarantine bool) error {
			var err error
			if lease != nil {
				if quarantine {
					err = errors.Join(fmt.Errorf("runner allocation %s was retained because cleanup could not be confirmed", lease.ID()), lease.Quarantine())
				} else {
					releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
					err = lease.Release(releaseCtx)
					cancel()
					if err != nil {
						err = errors.Join(fmt.Errorf("release runner allocation %s: %w", lease.ID(), err), lease.Quarantine())
					}
				}
			}
			e.runnerMu.Lock()
			<-e.runners[name].slots
			if root != nil {
				<-root.slots
			}
			close(e.runnerWake)
			e.runnerWake = make(chan struct{})
			e.runnerMu.Unlock()
			return err
		}
	}
	var owner *runnerState
	var timer *time.Timer
	var timeout <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		if owner != nil {
			e.runnerMu.Lock()
			owner.waiting--
			e.runnerMu.Unlock()
		}
	}()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			e.runnerMu.Unlock()
			return "", nil, err
		}
		name, lease, rootBusy, err := try()
		if probed != nil {
			probed()
			probed = nil
		}
		if err != nil {
			e.runnerMu.Unlock()
			return "", nil, err
		}
		if name != "" {
			e.runnerMu.Unlock()
			return name, release(name, lease), nil
		}
		if !rootBusy && owner == nil {
			for _, name := range candidates {
				runner := e.runners[name]
				if runner.waiting < runner.profile.QueueLimit {
					owner = runner
					break
				}
			}
			if owner != nil {
				owner.waiting++
				timer = time.NewTimer(owner.profile.QueueTimeout)
				timeout = timer.C
			}
		}
		wake := e.runnerWake
		e.runnerMu.Unlock()
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-timeout:
			return "", nil, errors.New("runner queue wait timed out")
		case <-wake:
		case <-ticker.C:
		}
		e.runnerMu.Lock()
	}
}

func contains(values []string, value string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}

func (e *engine) placement(job workflow.Job, name, fallback string, override bool) (string, string, error) {
	if len(e.runners) == 0 {
		if len(job.Tags) > 0 {
			return "", "", errors.New("tagged jobs require configured runner profiles")
		}
		return fallback, "", nil
	}
	candidates := e.matchingRunners(job, name, fallback, override)
	if len(candidates) > 0 {
		return e.runners[candidates[0]].profile.Backend, candidates[0], nil
	}
	return "", "", fmt.Errorf("no runner matches all job tags and workflow restrictions")
}

func (e *engine) matchingRunners(job workflow.Job, name, fallback string, override bool) []string {
	var candidates []string
	for _, runner := range e.runnerNames {
		profile := e.runners[runner].profile
		if override && profile.Backend != fallback {
			continue
		}
		if len(profile.Workflows) > 0 && !contains(profile.Workflows, name) {
			continue
		}
		if runnerMatchesTags(job, e.runners[runner]) {
			candidates = append(candidates, runner)
		}
	}
	return candidates
}

func inheritedCommand(defaults, command workflow.Command) workflow.Command {
	env := make(map[string]string, len(defaults.Env)+len(command.Env))
	for k, v := range defaults.Env {
		env[k] = v
	}
	for k, v := range command.Env {
		env[k] = v
	}
	command.Env = env
	if command.Image == "" {
		command.Image = defaults.Image
		if command.ImageEntrypoint == nil {
			command.ImageEntrypoint = append([]string(nil), defaults.ImageEntrypoint...)
		}
		if command.ImageOptions == nil && defaults.ImageOptions != nil {
			options := *defaults.ImageOptions
			options.PullPolicy = append([]string(nil), options.PullPolicy...)
			command.ImageOptions = &options
		}
	}
	if command.Dir == "" {
		command.Dir = defaults.Dir
	}
	return command
}

func commands(job workflow.Job) []workflow.Command {
	if len(job.Steps) == 0 {
		return []workflow.Command{job.Action}
	}
	result := make([]workflow.Command, len(job.Steps))
	for i, step := range job.Steps {
		result[i] = inheritedCommand(job.Action, step.Command)
	}
	return result
}

func (e *engine) checkJob(ctx context.Context, backend Backend, job workflow.Job) ([]workflow.Diagnostic, error) {
	var diagnostics []workflow.Diagnostic
	if len(job.SecretFiles) > 0 {
		if !secretfiles.PlatformSupported() {
			diagnostics = append(diagnostics, errorDiagnostic("plan.secret_files.unsupported_platform", "file-backed secrets are unsupported on Windows", job.ID))
		} else if support, ok := backend.(SecretFileBackend); !ok || !support.SupportsSecretFiles() {
			diagnostics = append(diagnostics, errorDiagnostic("plan.secret_files.unsupported", "selected backend does not support file-backed secrets", job.ID))
		}
	}
	for _, requirement := range job.Requirements {
		diagnostics = append(diagnostics, errorDiagnostic("plan.capability.unavailable", "unavailable execution capability: "+requirement, job.ID))
	}
	if item, ok := e.files.checkPages(job); ok {
		diagnostics = append(diagnostics, item)
	}
	if job.Hooks != nil && len(job.Hooks.PreGetSources) > 0 && (e.sources == nil || e.files.workspaces == nil) {
		diagnostics = append(diagnostics, errorDiagnostic("plan.sources.required", "pre-source hooks require an isolated workspace and SourcePreparer", job.ID))
	}
	if len(job.Services) > 0 && (len(job.Steps) > 0 || job.Hooks != nil && len(job.Hooks.PreGetSources) > 0) {
		diagnostics = append(diagnostics, errorDiagnostic("plan.services.unsupported", "service containers cannot be combined with steps or pre-source hooks", job.ID))
	}
	if env := job.Environment; env != nil {
		if provider, ok := e.deployments.(TimedDeploymentProvider); env.AutoStopIn != 0 && (!ok || !provider.SupportsEnvironmentTimers()) {
			diagnostics = append(diagnostics, errorDiagnostic("plan.environment.unsupported", "environment auto-stop timers are unavailable", job.ID))
		}
		if e.deployments == nil {
			diagnostics = append(diagnostics, errorDiagnostic("plan.environment.provider", "environment operations require a DeploymentProvider", job.ID))
		}
	}
	if job.Trigger != nil {
		if job.Environment != nil || job.Pages != nil || (job.Hooks != nil && len(job.Hooks.PreGetSources) > 0) || len(job.Services) > 0 || transfersFiles(job) {
			diagnostics = append(diagnostics, errorDiagnostic("plan.trigger.operation", "trigger jobs cannot own environments, Pages, source hooks, services, caches or artifacts; declare these on child jobs", job.ID))
		}
		return diagnostics, nil
	}
	list := commands(job)
	if job.Hooks != nil {
		for _, hook := range job.Hooks.PreGetSources {
			list = append(list, inheritedCommand(job.Action, hook))
		}
	}
	for _, command := range list {
		check := workflow.CloneJob(job)
		check.Action, check.Steps, check.Hooks = command, nil, nil
		items, err := backend.Check(ctx, check)
		if err != nil {
			return nil, err
		}
		diagnostics = append(diagnostics, items...)
	}
	return diagnostics, nil
}

type stepsBackend struct{ Backend }

func (backend stepsBackend) Execute(ctx context.Context, invocation JobInvocation, output JobOutput) (JobResult, error) {
	for _, command := range commands(invocation.Job) {
		if err := ctx.Err(); err != nil {
			return JobResult{}, err
		}
		step := invocation
		step.Job = workflow.CloneJob(invocation.Job)
		step.Job.Action, step.Job.Steps = command, nil
		result, err := backend.Backend.Execute(ctx, step, output)
		if err != nil || result.ExitCode != 0 || result.FailureKind != "" {
			return result, err
		}
	}
	return JobResult{}, nil
}

type rootExecution struct {
	slots    chan struct{}
	mu       sync.Mutex
	children int
	runIDs   map[string]bool
}
