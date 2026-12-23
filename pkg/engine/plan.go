package engine

import (
	"maps"

	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

// AllJobsSecretGrant authorizes a binding in all jobs of one workflow.
const AllJobsSecretGrant = "*"

type SecretGrant struct {
	// JobID may be AllJobsSecretGrant. An exact job grant takes precedence.
	JobID   string
	Binding string
	Ref     secret.Ref
}

type PlanRequest struct {
	// WorkflowIdentity is trusted controller-provided identity for the entire
	// compiled workflow tree. It is never inferred from workflow-authored names.
	WorkflowIdentity string
	Workflow         workflow.Workflow
	Jobs             []string
	// Selection filters apply to this workflow only; dependencies are always included.
	Stages           []string
	JobPatterns      []string
	JobRegexps       []string
	ExcludeJobs      []string
	From             []string
	Until            []string
	Backend          string
	BackendOverrides map[string]string
	SecretGrants     []SecretGrant
	// ChildSecretGrants explicitly authorizes bindings in each direct child's
	// workflow, keyed by trigger job ID. Grants never flow into grandchildren.
	ChildSecretGrants map[string][]SecretGrant
}

type PlannedJob struct {
	runner        string
	candidates    []string
	overridden    bool
	fallback      bool
	child         *Plan
	childRequest  PlanRequest
	job           workflow.Job
	backend       string
	grants        map[string]secret.Ref
	automatic     map[string]bool
	blockedReason string
}

func (job PlannedJob) Runner() string { return job.runner }

// Fallback reports whether the job is routed through the fallback backend.
func (job PlannedJob) Fallback() bool { return job.fallback }

// CandidateRunners lists the profiles eligible to execute this job, in
// preference order. A job without explicit routing has no candidates.
func (job PlannedJob) CandidateRunners() []string { return append([]string(nil), job.candidates...) }

// BlockedReason is non-empty when the job cannot run locally: no configured
// runner accepts it or it needs an unavailable capability.
func (job PlannedJob) BlockedReason() string { return job.blockedReason }

// Child returns the planned child workflow of a trigger job, or nil.
func (job PlannedJob) Child() *Plan { return job.child }

func (job PlannedJob) Job() workflow.Job {
	return cloneWorkflowJob(job.job)
}

func (job PlannedJob) Backend() string {
	return job.backend
}

type PlanResult struct {
	Plan        *Plan
	Diagnostics []workflow.Diagnostic
}

type Plan struct {
	diagnostics []workflow.Diagnostic
	identity    string
	name        string
	variables   []workflow.VariableDefinition
	policies    workflow.Policies
	jobs        []PlannedJob
	// An explicit environment stop requires each selected teardown to succeed,
	// even when the pipeline allows that job to fail during a normal run.
	environmentStops       map[string]bool
	linkedEnvironmentStops map[string]bool
}

func (plan *Plan) Name() string {
	if plan == nil {
		return ""
	}
	return plan.name
}

func (plan *Plan) Variables() []workflow.VariableDefinition {
	if plan == nil {
		return nil
	}
	return cloneWorkflowVariableDefinitions(plan.variables)
}

func (plan *Plan) Policies() workflow.Policies {
	if plan == nil {
		return workflow.Policies{}
	}
	return plan.policies
}

func (plan *Plan) Jobs() []PlannedJob {
	if plan == nil {
		return nil
	}
	jobs := make([]PlannedJob, len(plan.jobs))
	for i, job := range plan.jobs {
		jobs[i] = PlannedJob{
			job:           cloneWorkflowJob(job.job),
			backend:       job.backend,
			runner:        job.runner,
			candidates:    append([]string(nil), job.candidates...),
			overridden:    job.overridden,
			fallback:      job.fallback,
			child:         job.child,
			childRequest:  job.childRequest,
			grants:        cloneGrants(job.grants),
			automatic:     maps.Clone(job.automatic),
			blockedReason: job.blockedReason,
		}
	}
	return jobs
}

func cloneWorkflowVariableDefinitions(variables []workflow.VariableDefinition) []workflow.VariableDefinition {
	cloned := make([]workflow.VariableDefinition, len(variables))
	for i, variable := range variables {
		cloned[i] = variable
		cloned[i].Options = append([]string(nil), variable.Options...)
		if variable.Expand != nil {
			expand := *variable.Expand
			cloned[i].Expand = &expand
		}
	}
	return cloned
}
