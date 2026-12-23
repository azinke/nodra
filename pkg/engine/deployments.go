package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"

	"github.com/azinke/nodra/pkg/workflow"
)

// LocalDeployments records local environment lifecycle operations in memory.
// The engine executes stop jobs through its ordinary job execution path.
type LocalDeployments struct {
	mu      sync.Mutex
	records []DeploymentRecord
}

type DeploymentRecord struct {
	ID         string     `json:"id"`
	Deployment Deployment `json:"deployment"`
	Finished   bool       `json:"finished"`
	Result     JobResult  `json:"result"`
}

func NewLocalDeployments() *LocalDeployments { return &LocalDeployments{} }

func (provider *LocalDeployments) Start(ctx context.Context, deployment Deployment) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if deployment.Environment.AutoStopIn != 0 {
		return "", errors.New("local deployment records do not support auto-stop timers")
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	id := strconv.Itoa(len(provider.records) + 1)
	provider.records = append(provider.records, DeploymentRecord{ID: id, Deployment: deployment})
	return id, nil
}

// EnvironmentStopPlan runs the linked stop jobs and reuses completed
// prerequisites from the source deployment run.
type EnvironmentStopPlan struct {
	Plan    *Plan
	Options RunOptions
}

// PlanEnvironmentStop selects stop jobs linked to successful deployments of
// name in source. Calling this method explicitly authorizes those manual stop
// jobs. The caller must authenticate source against this plan's workflow and
// execution context before passing it here.
func (plan *Plan) PlanEnvironmentStop(name string, source RunResult) (EnvironmentStopPlan, error) {
	if plan == nil || name == "" || !workflow.ValidRunID(source.ID) || source.Outcome == "" {
		return EnvironmentStopPlan{}, errors.New("environment stop requires a plan, environment name and completed result")
	}
	results := make(map[string]JobRunResult, len(source.Jobs))
	for _, job := range source.Jobs {
		if _, exists := results[job.JobID]; exists {
			return EnvironmentStopPlan{}, fmt.Errorf("source run contains duplicate job %q", job.JobID)
		}
		results[job.JobID] = job
	}
	succeeded := func(id string) bool {
		status := results[id].Status
		return status == StatusSuccess || status == StatusReused
	}
	byID := make(map[string]PlannedJob, len(plan.jobs))
	for _, item := range plan.jobs {
		byID[item.job.ID] = item
	}
	stops := make(map[string]bool)
	var pending []string
	for _, item := range plan.jobs {
		env := item.job.Environment
		if env == nil || env.Name != name || env.OnStop == "" || !succeeded(item.job.ID) {
			continue
		}
		if recorded := results[item.job.ID].Environment; recorded == nil || *recorded != *env {
			return EnvironmentStopPlan{}, fmt.Errorf("run %s has different environment metadata for deployment job %q", source.ID, item.job.ID)
		}
		stop, planned := byID[env.OnStop]
		result := results[env.OnStop]
		if !planned || !result.Status.Terminal() {
			return EnvironmentStopPlan{}, fmt.Errorf("run %s has no completed result for environment stop job %q", source.ID, env.OnStop)
		}
		if recorded := result.Environment; recorded == nil || stop.job.Environment == nil || *recorded != *stop.job.Environment {
			return EnvironmentStopPlan{}, fmt.Errorf("run %s has different environment metadata for stop job %q", source.ID, env.OnStop)
		}
		pending = append(pending, item.job.ID, env.OnStop)
		if !succeeded(env.OnStop) {
			stops[env.OnStop] = true
		}
	}
	if len(stops) == 0 {
		return EnvironmentStopPlan{}, fmt.Errorf("run %s has no pending stop jobs linked to a successful deployment of environment %q", source.ID, name)
	}
	selected := make(map[string]bool)
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if selected[id] {
			continue
		}
		item, exists := byID[id]
		result := results[id]
		if !exists || !result.Status.Terminal() {
			return EnvironmentStopPlan{}, fmt.Errorf("run %s has no completed result for environment stop job or prerequisite %q", source.ID, id)
		}
		if stops[id] {
			if item.blockedReason != "" {
				return EnvironmentStopPlan{}, fmt.Errorf("environment stop job %q is blocked: %s", id, item.blockedReason)
			}
		} else if !DependencySatisfied(workflow.OnSuccessOrSkipped, result.Status, result.AllowedFailure) {
			return EnvironmentStopPlan{}, fmt.Errorf("environment stop prerequisite %q did not complete successfully, with an allowed failure or as skipped in run %s", id, source.ID)
		}
		selected[id] = true
		for _, dep := range item.job.Dependencies {
			if stops[id] && !stops[dep.JobID] && !dep.AnyOf && dep.Condition == workflow.OnSuccess && results[dep.JobID].Status == StatusSkipped {
				return EnvironmentStopPlan{}, fmt.Errorf("environment stop prerequisite %q was skipped in run %s", dep.JobID, source.ID)
			}
			if _, exists := byID[dep.JobID]; exists || !dep.Optional {
				pending = append(pending, dep.JobID)
			}
		}
	}

	focused := *plan
	focused.jobs = make([]PlannedJob, 0, len(selected))
	focused.environmentStops = stops
	retry := &RetryState{SourceRunID: source.ID, Jobs: make([]RetryJob, 0, len(selected))}
	options := RunOptions{Retry: retry}
	for _, item := range plan.jobs {
		id := item.job.ID
		if !selected[id] {
			continue
		}
		focused.jobs = append(focused.jobs, item)
		result := results[id]
		if stops[id] {
			retry.Jobs = append(retry.Jobs, RetryJob{JobID: id, Status: StatusFailed})
			if item.job.Manual {
				options.ApprovedManualJobs = append(options.ApprovedManualJobs, id)
			}
			continue
		}
		retry.Jobs = append(retry.Jobs, RetryJob{
			JobID: id, Status: result.Status, AllowedFailure: result.AllowedFailure, Tests: result.Tests,
			ArtifactsPublished: result.ArtifactsPublished, ArtifactRunID: result.ArtifactRunID, Attempt: result.ArtifactAttempt,
			keepTerminal: true,
		})
	}
	return EnvironmentStopPlan{Plan: &focused, Options: options}, nil
}

func (provider *LocalDeployments) Finish(ctx context.Context, id string, result JobResult) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	index, err := strconv.Atoi(id)
	if err != nil || index < 1 || index > len(provider.records) || provider.records[index-1].ID != id {
		return errors.New("unknown deployment")
	}
	record := &provider.records[index-1]
	if record.Finished {
		return errors.New("deployment is already finished")
	}
	record.Finished, record.Result = true, result
	return nil
}

func (provider *LocalDeployments) Records() []DeploymentRecord {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	return append([]DeploymentRecord(nil), provider.records...)
}
