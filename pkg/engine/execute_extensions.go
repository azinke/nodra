package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/azinke/nodra/pkg/workflow"
)

func (e *engine) executeExtended(ctx context.Context, planned PlannedJob, invocation JobInvocation, output JobOutput, producers []JobIdentity, options RunOptions, workflowName, workflowIdentity string) (attemptRun, []RunResult) {
	job := invocation.Job
	if job.Trigger != nil {
		options.root.mu.Lock()
		options.root.children++
		exceeded := options.root.children > 128 || options.depth >= 8
		options.root.mu.Unlock()
		if exceeded {
			return attemptRun{err: errors.New("child pipeline execution limit exceeded")}, nil
		}
		childOptions := options
		childOptions.depth++
		childOptions.parentRunID, childOptions.parentJobID = invocation.Identity.RunID, job.ID
		childOptions.RunID = job.Trigger.RunID
		childOptions.ApprovedManualJobs = nil
		childOptions.Supersession = SupersessionContext{}
		childCtx := ctx
		if job.Action.Timeout > 0 {
			var cancel context.CancelFunc
			childCtx, cancel = context.WithTimeout(ctx, job.Action.Timeout)
			defer cancel()
		}
		child, err := e.Run(childCtx, planned.child, childOptions)
		child.ParentRunID, child.ParentJobID = invocation.Identity.RunID, job.ID
		run := attemptRun{err: err}
		switch child.Outcome {
		case OutcomeFailed:
			run.result = JobResult{ExitCode: 1, FailureKind: workflow.FailureScript}
		case OutcomeCanceled:
			if run.err == nil {
				run.err = context.Canceled
			}
		case OutcomeIncomplete:
			run.result.childOutcome = OutcomeIncomplete
		}
		if errors.Is(childCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil &&
			(run.err == nil || errors.Is(run.err, context.DeadlineExceeded) || errors.Is(run.err, context.Canceled)) {
			run.err = nil
			run.result = JobResult{FailureKind: workflow.FailureJobTimeout}
		}
		return run, []RunResult{child}
	}
	releaseRoot, err := options.root.acquire(ctx)
	if err != nil {
		return attemptRun{err: err}, nil
	}
	defer releaseRoot()
	runnerName := ""
	backendName := planned.backend
	if planned.runner != "" {
		name, release, err := e.acquireRunner(ctx, planned.candidates)
		if err != nil {
			return attemptRun{err: fmt.Errorf("acquire runner %q: %w", planned.runner, err)}, nil
		}
		defer release()
		runnerName = name
		backendName = e.runners[name].profile.Backend
	}
	attemptCtx := ctx
	if job.Action.Timeout > 0 {
		var cancel context.CancelFunc
		attemptCtx, cancel = context.WithTimeout(ctx, job.Action.Timeout)
		defer cancel()
	}
	var deploymentID string
	if job.Environment != nil {
		deploymentID, err = e.deployments.Start(attemptCtx, Deployment{
			Identity: invocation.Identity, WorkflowName: workflowName, WorkflowIdentity: workflowIdentity, Environment: *job.Environment,
		})
		if err != nil {
			return attemptRun{err: fmt.Errorf("start deployment: %w", err)}, nil
		}
	}
	run := e.files.run(attemptCtx, stepsBackend{e.backends[backendName]}, invocation, output, producers)
	run.runner = runnerName
	if errors.Is(attemptCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil &&
		(run.err == nil || errors.Is(run.err, context.DeadlineExceeded) || errors.Is(run.err, context.Canceled)) {
		run.result = JobResult{FailureKind: workflow.FailureJobTimeout}
		run.err = nil
	}
	if job.Environment != nil {
		result := run.result
		if run.err != nil {
			result.FailureKind = workflow.FailureInfrastructure
			if ctx.Err() != nil || errors.Is(run.err, context.Canceled) {
				result.FailureKind = workflow.FailureCanceled
			}
		}
		if err := e.deployments.Finish(context.WithoutCancel(ctx), deploymentID, result); err != nil {
			run.err = errors.Join(run.err, fmt.Errorf("finish deployment: %w", err))
		}
	}
	return run, nil
}
