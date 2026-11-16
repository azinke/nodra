package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

type Backend interface {
	// Implementations must be safe for concurrent calls from overlapping plans and runs.
	Check(ctx context.Context, job workflow.Job) ([]workflow.Diagnostic, error)
	Execute(ctx context.Context, invocation JobInvocation, output JobOutput) (JobResult, error)
}

type EventSink interface {
	// Emits are serial within a run, but may be concurrent across runs.
	Emit(ctx context.Context, event Event) error
}

type Options struct {
	Backends map[string]Backend
	Events   EventSink
	// Output may be called concurrently across runs and jobs.
	Output  func(context.Context, JobIdentity) (JobOutput, error)
	Secrets secret.Provider
}

type Engine interface {
	Plan(ctx context.Context, request PlanRequest) (PlanResult, error)
	Run(ctx context.Context, plan *Plan, options RunOptions) (RunResult, error)
}

type engine struct {
	backends map[string]Backend
	events   EventSink
	output   func(context.Context, JobIdentity) (JobOutput, error)
	secrets  secret.Provider
}

// New validates and copies backend bindings for an engine instance.
func New(options Options) (Engine, error) {
	if len(options.Backends) == 0 {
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
	return &engine{
		backends: backends,
		events:   options.Events,
		output:   options.Output,
		secrets:  options.Secrets,
	}, nil
}

func (e *engine) Plan(ctx context.Context, request PlanRequest) (PlanResult, error) {
	diagnostics := request.Workflow.Validate()
	jobs := request.Workflow.Jobs()
	if len(jobs) == 0 {
		diagnostics = append(diagnostics, errorDiagnostic("plan.workflow.empty", "workflow must contain at least one job", ""))
	}
	if strings.TrimSpace(request.Backend) == "" {
		diagnostics = append(diagnostics, errorDiagnostic("plan.backend.empty", "default backend must not be empty", ""))
	}
	if len(diagnostics) > 0 {
		return PlanResult{Diagnostics: diagnostics}, nil
	}

	selected, selectionDiagnostics := selectJobs(request, jobs)
	diagnostics = append(diagnostics, selectionDiagnostics...)
	if hasErrors(diagnostics) {
		return PlanResult{Diagnostics: diagnostics}, nil
	}
	ordered := topologicalJobs(jobs, selected)
	grants, grantDiagnostics := e.checkSecretGrants(request, jobs, ordered)
	diagnostics = append(diagnostics, grantDiagnostics...)
	if hasErrors(diagnostics) {
		return PlanResult{Diagnostics: diagnostics}, nil
	}

	planned := make([]PlannedJob, 0, len(ordered))
	for _, job := range ordered {
		if err := ctx.Err(); err != nil {
			return PlanResult{}, err
		}
		// Transfer cannot run safely until the backend provides isolated
		// workspaces and race-safe, non-clobbering materialization.
		if job.Artifacts != nil && (len(job.Artifacts.Paths) > 0 || len(job.Artifacts.Producers) > 0) {
			diagnostics = append(diagnostics, errorDiagnostic("plan.artifact.unsupported", "artifact transfer requires isolated workspaces and safe materialization, which are not available", job.ID))
			continue
		}
		backendName := request.Backend
		if override, ok := request.BackendOverrides[job.ID]; ok {
			backendName = override
		}
		backend, ok := e.backends[backendName]
		if !ok {
			diagnostics = append(diagnostics, errorDiagnostic("plan.backend.missing", fmt.Sprintf("backend %q is not configured", backendName), job.ID))
			continue
		}
		checkDiagnostics, err := backend.Check(ctx, cloneWorkflowJob(job))
		if err != nil {
			return PlanResult{}, fmt.Errorf("check backend %q for job %q: %w", backendName, job.ID, err)
		}
		for _, item := range checkDiagnostics {
			if item.JobID == "" {
				item.JobID = job.ID
			}
			diagnostics = append(diagnostics, item)
		}
		planned = append(planned, PlannedJob{job: cloneWorkflowJob(job), backend: backendName, grants: cloneGrants(grants[job.ID])})
	}
	if hasErrors(diagnostics) {
		return PlanResult{Diagnostics: diagnostics}, nil
	}
	return PlanResult{
		Plan:        &Plan{name: request.Workflow.Name(), variables: request.Workflow.Variables(), policies: request.Workflow.Policies(), jobs: planned},
		Diagnostics: append([]workflow.Diagnostic(nil), diagnostics...),
	}, nil
}

func selectJobs(request PlanRequest, jobs []workflow.Job) (map[string]struct{}, []workflow.Diagnostic) {
	byID := make(map[string]workflow.Job, len(jobs))
	for _, job := range jobs {
		byID[job.ID] = job
	}
	selected := make(map[string]struct{}, len(jobs))
	var diagnostics []workflow.Diagnostic
	requested := request.Jobs
	if len(requested) == 0 {
		for _, job := range jobs {
			selected[job.ID] = struct{}{}
		}
	} else {
		seen := make(map[string]struct{}, len(requested))
		for _, id := range requested {
			if _, duplicate := seen[id]; duplicate {
				diagnostics = append(diagnostics, errorDiagnostic("plan.job.duplicate", fmt.Sprintf("job %q was selected more than once", id), id))
				continue
			}
			seen[id] = struct{}{}
			if _, exists := byID[id]; !exists {
				diagnostics = append(diagnostics, errorDiagnostic("plan.job.missing", fmt.Sprintf("selected job %q does not exist", id), id))
				continue
			}
			selected[id] = struct{}{}
		}
	}

	queue := append([]string(nil), request.Jobs...)
	for head := 0; head < len(queue); head++ {
		id := queue[head]
		for _, dependency := range byID[id].Dependencies {
			if _, exists := byID[dependency.JobID]; !exists {
				continue
			}
			if _, alreadySelected := selected[dependency.JobID]; alreadySelected {
				continue
			}
			selected[dependency.JobID] = struct{}{}
			queue = append(queue, dependency.JobID)
		}
	}
	var unknownOverrides []string
	for id := range request.BackendOverrides {
		if _, exists := byID[id]; !exists {
			unknownOverrides = append(unknownOverrides, id)
		}
	}
	sort.Strings(unknownOverrides)
	for _, id := range unknownOverrides {
		diagnostics = append(diagnostics, errorDiagnostic("plan.backend_override.job_missing", fmt.Sprintf("backend override refers to unknown job %q", id), id))
	}
	return selected, diagnostics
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

func cloneWorkflowJob(job workflow.Job) workflow.Job {
	if job.Artifacts != nil {
		spec := *job.Artifacts
		spec.Paths = append([]string(nil), spec.Paths...)
		spec.Producers = append([]string(nil), spec.Producers...)
		job.Artifacts = &spec
	}
	if job.Group != nil {
		group := *job.Group
		job.Group = &group
	}
	if job.Secrets != nil {
		bindings := make(map[string]string, len(job.Secrets))
		for name, destination := range job.Secrets {
			bindings[name] = destination
		}
		job.Secrets = bindings
	}
	job.Action.Args = append([]string(nil), job.Action.Args...)
	if job.Action.Env != nil {
		env := make(map[string]string, len(job.Action.Env))
		for key, value := range job.Action.Env {
			env[key] = value
		}
		job.Action.Env = env
	}
	job.Dependencies = append([]workflow.Dependency(nil), job.Dependencies...)
	job.AllowFailureExitCodes = append([]int(nil), job.AllowFailureExitCodes...)
	if job.RetryPolicy != nil {
		policy := *job.RetryPolicy
		policy.When = append([]workflow.FailureKind(nil), policy.When...)
		policy.ExitCodes = append([]int(nil), policy.ExitCodes...)
		job.RetryPolicy = &policy
	}
	return job
}
