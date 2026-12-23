package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

type Backend interface {
	// Implementations must be safe for concurrent calls from overlapping plans and runs.
	Check(ctx context.Context, job workflow.Job) ([]workflow.Diagnostic, error)
	Execute(ctx context.Context, invocation JobInvocation, output JobOutput) (JobResult, error)
}

// WritableWorkspaceBackend reports whether a single-command job requires
// workspace permissions suitable for an independently chosen execution user.
type WritableWorkspaceBackend interface {
	NeedsWritableWorkspace(job workflow.Job) bool
}

// ContainerWorkspaceBackend reports whether a single-command job uses a
// container workspace.
type ContainerWorkspaceBackend interface {
	UsesContainerWorkspace(job workflow.Job) bool
}

// SecretFileBackend reports whether a backend can inject file-backed secrets.
// The engine owns the paths for one attempt and keeps them valid across all
// Execute calls in that attempt, removing them after backend cleanup completes.
// Backends must not retain the paths or expose them to service containers.
type SecretFileBackend interface {
	SupportsSecretFiles() bool
}

type EventSink interface {
	// Emits are serial within a run, but may be concurrent across runs.
	Emit(ctx context.Context, event Event) error
}

type Options struct {
	ChildLoader     ChildLoader
	ChildWorkspaces map[string]ChildWorkspace
	Runners         map[string]RunnerProfile
	// FallbackBackend optionally runs jobs with no matching runner tags.
	// It does not bypass matching runners' restrictions or capabilities.
	FallbackBackend string
	// RunnerAllocator optionally coordinates runner capacity with other engines.
	RunnerAllocator RunnerAllocator
	Sources         SourcePreparer
	Deployments     DeploymentProvider
	Backends        map[string]Backend
	Events          EventSink
	// Output may be called concurrently across runs and jobs.
	Output    func(context.Context, JobIdentity) (JobOutput, error)
	Secrets   secret.Provider
	Variables VariableProvider
	// CrossProjectVariables are separately authorized bindings for child
	// pipelines that execute in a different project's workspace.
	CrossProjectVariables VariableProvider
	// VariableOverrides lists caller-defined names that take precedence over
	// the runtime variable provider.
	VariableOverrides []string
	// Workspaces gives every attempt its own workspace. Without it, all jobs
	// share each backend's configured workspace and artifacts and caches are
	// not transferred, because jobs already see each other's files.
	Workspaces WorkspaceProvider
	// Files keeps artifacts and caches between workspaces. Running jobs that
	// declare artifacts or caches requires it when Workspaces is set.
	Files FileStore
	// ProjectArtifacts restores cross-project artifact inputs before local ones.
	ProjectArtifacts ProjectArtifactRestorer
	// PipelineStatuses resolves status-only pipeline jobs.
	PipelineStatuses PipelineStatusProvider
	// Pages enables local deployment of successful Pages jobs. Without it,
	// those jobs run without deploying. Deployment also requires Workspaces
	// and, when running, Files implementing PagesPublisher.
	Pages bool
}

type Engine interface {
	Plan(ctx context.Context, request PlanRequest) (PlanResult, error)
	Run(ctx context.Context, plan *Plan, options RunOptions) (RunResult, error)
}

type engine struct {
	pipelineStatuses      PipelineStatusProvider
	childLoader           ChildLoader
	childWorkspaces       map[string]ChildWorkspace
	artifactScope         string
	runnerParent          *engine
	runnerNames           []string
	runnerMu              sync.Mutex
	runnerWake            chan struct{}
	runners               map[string]*runnerState
	fallbackBackend       string
	allocator             RunnerAllocator
	sources               SourcePreparer
	deployments           DeploymentProvider
	backends              map[string]Backend
	events                EventSink
	output                func(context.Context, JobIdentity) (JobOutput, error)
	secrets               secret.Provider
	variables             VariableProvider
	crossProjectVariables VariableProvider
	variableOverrides     map[string]bool
	files                 *fileTransfer
}

// New validates and copies backend bindings for an engine instance.
func New(options Options) (Engine, error) {
	if options.Sources != nil && options.Workspaces == nil {
		return nil, errors.New("source preparation requires an isolated workspace provider")
	}
	if len(options.Backends) == 0 && options.PipelineStatuses == nil {
		return nil, errors.New("at least one execution backend is required")
	}
	backends := make(map[string]Backend, len(options.Backends))
	for name, backend := range options.Backends {
		if strings.TrimSpace(name) == "" {
			return nil, errors.New("backend name must not be empty")
		}
		if backend == nil {
			return nil, fmt.Errorf("backend %q must not be nil", name)
		}
		backends[name] = backend
	}
	if options.FallbackBackend != "" && backends[options.FallbackBackend] == nil {
		return nil, fmt.Errorf("fallback backend %q is not configured", options.FallbackBackend)
	}
	runners := make(map[string]*runnerState, len(options.Runners))
	for name, profile := range options.Runners {
		if strings.TrimSpace(name) == "" || backends[profile.Backend] == nil || profile.Concurrency < 1 ||
			profile.QueueLimit < 0 || profile.QueueTimeout < 0 || (profile.QueueLimit > 0 && profile.QueueTimeout == 0) {
			return nil, fmt.Errorf("runner %q requires a backend, positive concurrency, and bounded nonnegative queue settings", name)
		}
		for _, list := range [][]string{profile.Tags, profile.Workflows} {
			for _, value := range list {
				if strings.TrimSpace(value) == "" {
					return nil, fmt.Errorf("runner %q contains an empty tag or workflow", name)
				}
			}
		}
		profile.Tags = append([]string(nil), profile.Tags...)
		profile.Workflows = append([]string(nil), profile.Workflows...)
		tags := make(map[string]bool, len(profile.Tags))
		for _, tag := range profile.Tags {
			tags[tag] = true
		}
		runners[name] = &runnerState{profile: profile, tags: tags, slots: make(chan struct{}, profile.Concurrency)}
	}
	runnerNames := make([]string, 0, len(runners))
	for name := range runners {
		runnerNames = append(runnerNames, name)
	}
	sort.Strings(runnerNames)
	overrides := make(map[string]bool, len(options.VariableOverrides))
	for _, name := range options.VariableOverrides {
		overrides[strings.ToUpper(name)] = true
	}
	return &engine{
		pipelineStatuses: options.PipelineStatuses,
		childLoader:      options.ChildLoader, childWorkspaces: cloneChildWorkspaces(options.ChildWorkspaces),
		runnerNames: runnerNames,
		runnerWake:  make(chan struct{}),
		runners:     runners, fallbackBackend: options.FallbackBackend, allocator: options.RunnerAllocator,
		sources: options.Sources, deployments: options.Deployments,
		backends:  backends,
		events:    options.Events,
		output:    options.Output,
		secrets:   options.Secrets,
		variables: options.Variables, crossProjectVariables: options.CrossProjectVariables, variableOverrides: overrides,
		files: &fileTransfer{
			workspaces: options.Workspaces, files: options.Files, sources: options.Sources,
			projectArtifacts: options.ProjectArtifacts, pages: options.Pages,
		},
	}, nil
}

func (e *engine) Plan(ctx context.Context, request PlanRequest) (PlanResult, error) {
	diagnostics := request.Workflow.Validate()
	jobs := request.Workflow.Jobs()
	if len(jobs) == 0 {
		diagnostics = append(diagnostics, errorDiagnostic("plan.workflow.empty", "workflow must contain at least one job", ""))
	}
	if strings.TrimSpace(request.Backend) == "" && len(e.runners) == 0 && slices.ContainsFunc(jobs, func(job workflow.Job) bool {
		return job.PipelineStatus == nil
	}) {
		diagnostics = append(diagnostics, errorDiagnostic("plan.backend.empty", "default backend must not be empty", ""))
	}
	if len(diagnostics) > 0 {
		return PlanResult{Diagnostics: diagnostics}, nil
	}

	selected, selectionDiagnostics := selectJobs(request, jobs)
	diagnostics = append(diagnostics, selectionDiagnostics...)
	diagnostics = append(diagnostics, e.checkChildGrants(request, jobs)...)
	if hasErrors(diagnostics) {
		return PlanResult{Diagnostics: diagnostics}, nil
	}
	ordered := topologicalJobs(jobs, selected)
	grants, automatic, grantDiagnostics := e.checkSecretGrants(request, jobs, ordered)
	diagnostics = append(diagnostics, grantDiagnostics...)
	if hasErrors(diagnostics) {
		return PlanResult{Diagnostics: diagnostics}, nil
	}

	if item, ok := e.files.sharedWarning(ordered); ok {
		diagnostics = append(diagnostics, item)
	}
	planned := make([]PlannedJob, 0, len(ordered))
	for _, job := range ordered {
		if err := ctx.Err(); err != nil {
			return PlanResult{}, err
		}
		if item, ok := e.files.checkProjectArtifacts(job); ok {
			diagnostics = append(diagnostics, item)
			continue
		}
		missingCapability := ""
		if len(job.Requirements) > 0 {
			missingCapability = "unavailable execution capability: " + strings.Join(job.Requirements, ", ")
		}
		for _, requirement := range job.Requirements {
			diagnostics = append(diagnostics, workflow.Diagnostic{
				Severity: workflow.SeverityWarning, Code: "plan.capability.unavailable",
				Message: "unavailable execution capability: " + requirement, JobID: job.ID,
			})
		}
		if job.PipelineStatus != nil {
			if e.pipelineStatuses == nil {
				diagnostics = append(diagnostics, errorDiagnostic("plan.pipeline_status.provider", "pipeline status jobs require an online PipelineStatusProvider", job.ID))
			}
			planned = append(planned, PlannedJob{job: cloneWorkflowJob(job), blockedReason: missingCapability})
			continue
		}
		backendName := request.Backend
		override, overridden := request.BackendOverrides[job.ID]
		if overridden {
			backendName = override
		}
		runnerName := ""
		var candidates []string
		blockedReason := ""
		fallback := false
		canFallback := e.fallbackBackend != "" &&
			(backendName == e.fallbackBackend || (!overridden && backendName == ""))
		if job.Trigger == nil && len(e.runners) > 0 {
			matches := e.matchingRunners(job, request.WorkflowIdentity, backendName, overridden)
			if len(matches) == 0 {
				if e.hasRunnerForTags(job) {
					diagnostics = append(diagnostics, errorDiagnostic("plan.runner.no_match", "no runner matches all tags and workflow restrictions", job.ID))
					continue
				}
				if canFallback {
					backendName, fallback = e.fallbackBackend, true
				} else {
					blockedReason = "no configured runner matches the job tags and workflow restrictions"
					diagnostics = append(diagnostics, workflow.Diagnostic{
						Severity: workflow.SeverityWarning, Code: "plan.runner.no_match", Message: blockedReason, JobID: job.ID,
					})
				}
			}
			checked := make(map[string]bool)
			supported := make(map[string]bool)
			var rejected []workflow.Diagnostic
			for _, name := range matches {
				candidateBackend := e.runners[name].profile.Backend
				if !checked[candidateBackend] {
					checked[candidateBackend] = true
					items, err := e.checkJob(ctx, e.backends[candidateBackend], cloneWorkflowJob(job))
					if err != nil {
						return PlanResult{}, fmt.Errorf("check runner backend %q for job %q: %w", candidateBackend, job.ID, err)
					}
					for i := range items {
						if items[i].JobID == "" {
							items[i].JobID = job.ID
						}
					}
					supported[candidateBackend] = !hasErrors(items)
					if supported[candidateBackend] {
						diagnostics = append(diagnostics, items...)
					} else {
						rejected = append(rejected, items...)
					}
				}
				if supported[candidateBackend] {
					candidates = append(candidates, name)
				}
			}
			if len(matches) > 0 && len(candidates) == 0 {
				diagnostics = append(diagnostics, rejected...)
				diagnostics = append(diagnostics, errorDiagnostic("plan.runner.no_match", "no runner matches all tags, capabilities and workflow restrictions", job.ID))
				continue
			}
			if len(candidates) > 0 {
				runnerName = candidates[0]
				backendName = e.runners[runnerName].profile.Backend
			}
		} else if job.Trigger == nil {
			if len(job.Tags) > 0 {
				if canFallback {
					backendName, fallback = e.fallbackBackend, true
				} else {
					blockedReason = "no configured runner matches the job tags"
					diagnostics = append(diagnostics, workflow.Diagnostic{
						Severity: workflow.SeverityWarning, Code: "plan.runner.no_match", Message: blockedReason, JobID: job.ID,
					})
				}
			} else {
				var err error
				backendName, runnerName, err = e.placement(job, request.WorkflowIdentity, backendName, overridden)
				if err != nil {
					diagnostics = append(diagnostics, errorDiagnostic("plan.runner.no_match", err.Error(), job.ID))
					continue
				}
			}
		}
		if fallback {
			message := "using the automatic fallback runner; job tags are not enforced and required capabilities may be unavailable"
			if len(job.Tags) == 0 {
				message = "no configured runner accepts this untagged job; using the automatic fallback runner"
			}
			diagnostics = append(diagnostics, workflow.Diagnostic{
				Severity: workflow.SeverityWarning, Code: "plan.runner.fallback",
				Message: message, JobID: job.ID,
			})
		}
		backend, ok := e.backends[backendName]
		if !ok && job.Trigger == nil && blockedReason == "" {
			diagnostics = append(diagnostics, errorDiagnostic("plan.backend.missing", fmt.Sprintf("backend %q is not configured", backendName), job.ID))
			continue
		}
		if len(candidates) == 0 && blockedReason == "" {
			checkDiagnostics, err := e.checkJob(ctx, backend, cloneWorkflowJob(job))
			if err != nil {
				return PlanResult{}, fmt.Errorf("check backend %q for job %q: %w", backendName, job.ID, err)
			}
			for _, item := range checkDiagnostics {
				if item.JobID == "" {
					item.JobID = job.ID
				}
				diagnostics = append(diagnostics, item)
			}
		}
		var child *Plan
		childRequest := PlanRequest{Backend: request.Backend, WorkflowIdentity: request.WorkflowIdentity,
			SecretGrants: append([]SecretGrant(nil), request.ChildSecretGrants[job.ID]...)}
		if job.Trigger != nil && job.Trigger.Workspace != "" {
			binding, exists := e.childWorkspaces[job.Trigger.Workspace]
			if !exists || binding.Workspaces == nil {
				diagnostics = append(diagnostics, errorDiagnostic("plan.trigger.workspace", "trigger requires an explicitly configured isolated child workspace", job.ID))
			} else {
				childRequest.WorkflowIdentity = binding.Identity
			}
		}
		if job.Trigger != nil && job.Trigger.Source != nil {
			if e.childLoader == nil {
				diagnostics = append(diagnostics, errorDiagnostic("plan.trigger.loader", "deferred child workflow requires a child loader", job.ID))
			}
			if e.files.workspaces == nil {
				diagnostics = append(diagnostics, errorDiagnostic("plan.trigger.isolation", "deferred child workflows require isolated workspaces and published artifacts", job.ID))
			}
		}
		if job.Trigger != nil && job.Trigger.Workflow != nil {
			childEngine, bindingErr := e.childEngine(job.Trigger.Workspace)
			if bindingErr != nil {
				continue
			}
			childResult, err := childEngine.Plan(ctx, childRequest.withWorkflow(*job.Trigger.Workflow))
			if err != nil {
				return PlanResult{}, err
			}
			diagnostics = append(diagnostics, childResult.Diagnostics...)
			child = childResult.Plan
			if job.Trigger.Strategy == "" {
				diagnostics = append(diagnostics, workflow.Diagnostic{Severity: workflow.SeverityWarning, Code: "plan.trigger.local_sync",
					Message: "local default triggers synchronously await and propagate the child outcome; hosted asynchronous creation semantics are not emulated", JobID: job.ID})
			}
		}
		if missingCapability != "" {
			blockedReason = missingCapability
		}
		planned = append(planned, PlannedJob{
			job: cloneWorkflowJob(job), backend: backendName, runner: runnerName, candidates: candidates,
			overridden: overridden, fallback: fallback, child: child, childRequest: childRequest, grants: cloneGrants(grants[job.ID]), automatic: automatic[job.ID], blockedReason: blockedReason,
		})
	}
	if hasErrors(diagnostics) {
		return PlanResult{Diagnostics: diagnostics}, nil
	}
	var linkedStops map[string]bool
	for _, job := range jobs {
		if env := job.Environment; env != nil && env.OnStop != "" {
			if linkedStops == nil {
				linkedStops = make(map[string]bool)
			}
			linkedStops[env.OnStop] = true
		}
	}
	return PlanResult{
		Plan: &Plan{
			identity: request.WorkflowIdentity, name: request.Workflow.Name(), variables: request.Workflow.Variables(),
			policies: request.Workflow.Policies(), jobs: planned, linkedEnvironmentStops: linkedStops,
		},
		Diagnostics: append([]workflow.Diagnostic(nil), diagnostics...),
	}, nil
}

func (e *engine) hasRunnerForTags(job workflow.Job) bool {
	for _, name := range e.runnerNames {
		if runnerMatchesTags(job, e.runners[name]) {
			return true
		}
	}
	return false
}

func runnerMatchesTags(job workflow.Job, runner *runnerState) bool {
	if len(job.Tags) == 0 && !runner.profile.RunUntagged {
		return false
	}
	for _, tag := range job.Tags {
		if !runner.tags[tag] {
			return false
		}
	}
	return true
}

func topologicalJobs(jobs []workflow.Job, selected map[string]struct{}) []workflow.Job {
	byID := make(map[string]workflow.Job, len(jobs))
	for _, job := range jobs {
		byID[job.ID] = job
	}
	indegree := make(map[string]int, len(selected))
	dependents := make(map[string][]string, len(selected))
	ready := make([]string, 0, len(selected))
	for _, job := range jobs {
		if _, included := selected[job.ID]; !included {
			continue
		}
		for _, dependency := range job.Dependencies {
			if _, included := selected[dependency.JobID]; !included {
				continue
			}
			indegree[job.ID]++
			dependents[dependency.JobID] = append(dependents[dependency.JobID], job.ID)
		}
		if indegree[job.ID] == 0 {
			ready = append(ready, job.ID)
		}
	}
	ordered := make([]workflow.Job, 0, len(selected))
	for head := 0; head < len(ready); head++ {
		id := ready[head]
		ordered = append(ordered, byID[id])
		for _, dependent := range dependents[id] {
			indegree[dependent]--
			if indegree[dependent] == 0 {
				ready = append(ready, dependent)
			}
		}
	}
	return ordered
}

func errorDiagnostic(code, message, jobID string) workflow.Diagnostic {
	return workflow.Diagnostic{Severity: workflow.SeverityError, Code: code, Message: message, JobID: jobID}
}

func hasErrors(diagnostics []workflow.Diagnostic) bool {
	for _, item := range diagnostics {
		if item.Severity == workflow.SeverityError {
			return true
		}
	}
	return false
}

func cloneWorkflowJob(job workflow.Job) workflow.Job { return workflow.CloneJob(job) }
