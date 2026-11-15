package engine

import (
	"github.com/azinke/nodra/pkg/workflow"
)

type PlanRequest struct {
	Workflow         workflow.Workflow
	Jobs             []string
	Backend          string
	BackendOverrides map[string]string
}

type PlannedJob struct {
	job     workflow.Job
	backend string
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
	jobs []PlannedJob
}

func (plan *Plan) Jobs() []PlannedJob {
	if plan == nil {
		return nil
	}
	jobs := make([]PlannedJob, len(plan.jobs))
	for i, job := range plan.jobs {
		jobs[i] = PlannedJob{job: cloneWorkflowJob(job.job), backend: job.backend}
	}
	return jobs
}
