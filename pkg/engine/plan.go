package engine

import (
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

type SecretGrant struct {
	JobID   string
	Binding string
	Ref     secret.Ref
}

type PlanRequest struct {
	Workflow         workflow.Workflow
	Jobs             []string
	Backend          string
	BackendOverrides map[string]string
	SecretGrants     []SecretGrant
}

type PlannedJob struct {
	job     workflow.Job
	backend string
	grants  map[string]secret.Ref
}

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
	name      string
	variables []workflow.VariableDefinition
	policies  workflow.Policies
	jobs      []PlannedJob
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
		jobs[i] = PlannedJob{job: cloneWorkflowJob(job.job), backend: job.backend, grants: cloneGrants(job.grants)}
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
