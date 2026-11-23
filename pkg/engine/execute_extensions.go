package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/azinke/nodra/pkg/workflow"
)

var errRunnerCleanup = errors.New("runner allocation cleanup failed")

func (e *engine) executeExtended(ctx context.Context, planned PlannedJob, invocation JobInvocation, output JobOutput, producers []JobIdentity, options RunOptions, workflowName, workflowIdentity string, registry *redactions) (outcome attemptRun, children []RunResult) {
	job := invocation.Job
	if job.PipelineStatus != nil {
		return e.executePipelineStatus(ctx, job), nil
	}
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
		if childOptions.RunID == "" && job.Trigger.Source != nil {
			var err error
			childOptions.RunID, err = NewRunID()
			if err != nil {
				return attemptRun{err: fmt.Errorf("create child run identity: %w", err)}, nil
			}
		}
		childOptions.ApprovedManualJobs = append([]string(nil), options.childApprovals[job.ID]...)
		// A live approval channel belongs to this run's plan. A child must
		// not claim a parent's approval or wait for an unreachable controller.
		childOptions.ManualApprovals = nil
		childOptions.Retry = nil
		if options.Retry != nil {
			childOptions.Retry = options.Retry.Children[job.ID]
		}
		childOptions.Supersession = SupersessionContext{}
		if job.Trigger.Workspace != "" {
			binding := e.childWorkspaces[job.Trigger.Workspace]
			childOptions.CoordinationScope, childOptions.Supersession = binding.CoordinationScope, binding.Supersession
			if options.SuppressSupersession {
				childOptions.Supersession.NewCommit = false
			}
		}
		childCtx := ctx
		if job.Action.Timeout > 0 {
			var cancel context.CancelFunc
			childCtx, cancel = context.WithTimeout(ctx, job.Action.Timeout)
			defer cancel()
		}
		failChild := func(err error) attemptRun {
			if errors.Is(childCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil && onlyCancellation(err) {
				return attemptRun{result: JobResult{FailureKind: workflow.FailureJobTimeout}}
			}
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return attemptRun{err: err}
			}
			return attemptRun{result: JobResult{FailureKind: workflow.FailureRunnerSystem}, warnings: []string{err.Error()}}
		}
		childPlan, err := e.loadChildPlan(childCtx, planned, childOptions.RunID, options)
		if err != nil {
			return failChild(err), nil
		}
		childEngine, err := e.childEngine(job.Trigger.Workspace)
		if err != nil {
			return failChild(err), nil
		}
		ancestors := make([]string, 0, len(options.upstream))
		for id := range options.upstream {
			ancestors = append(ancestors, id)
		}
		for _, item := range checkUpstreamRuns(childPlan, ancestors, childOptions.RunID, childEngine.files.workspaces == nil) {
			if item.Severity == workflow.SeverityError {
				return failChild(errors.New(item.Message)), nil
			}
		}
		child, err := childEngine.Run(childCtx, childPlan, childOptions)
		if err != nil && child.ID == "" {
			return failChild(err), nil
		}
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
			for _, job := range child.Jobs {
				if job.Status == StatusBlocked {
					run.result.childBlockedReason = fmt.Sprintf("child job %q is blocked: %s", job.JobID, job.BlockedReason)
					break
				}
			}
		}
		if errors.Is(childCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil &&
			onlyCancellation(run.err) {
			run.err = nil
			run.result = JobResult{FailureKind: workflow.FailureJobTimeout}
		}
		return run, []RunResult{child}
	}
	var err error
	runnerName := ""
	backendName := planned.backend
	if planned.runner != "" {
		name, release, err := e.acquireRunner(ctx, planned.candidates, invocation.Identity, options.root)
		if err != nil {
			return attemptRun{err: fmt.Errorf("acquire runner %q: %w", planned.runner, err)}, nil
		}
		defer func() {
			quarantine := outcome.backendInvoked && outcome.err != nil && !onlyCancellation(outcome.err)
			releaseErr := release(quarantine)
			if releaseErr != nil && (errors.Is(outcome.err, context.Canceled) || errors.Is(outcome.err, context.DeadlineExceeded)) {
				outcome.warn("runner allocation cleanup: %v", releaseErr)
			}
			if releaseErr != nil {
				outcome.err = errors.Join(outcome.err, errRunnerCleanup, releaseErr)
			}
		}()
		runnerName = name
		backendName = e.runners[name].profile.Backend
	} else {
		releaseRoot, err := options.root.acquire(ctx)
		if err != nil {
			return attemptRun{err: err}, nil
		}
		defer releaseRoot()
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
			Identity: invocation.Identity, Scope: e.artifactScope, WorkflowName: workflowName, WorkflowIdentity: workflowIdentity, Environment: *job.Environment,
		})
		if err != nil {
			return attemptRun{err: fmt.Errorf("start deployment: %w", err)}, nil
		}
	}
	run := e.files.run(attemptCtx, stepsBackend{e.backends[backendName]}, invocation, output, producers, registry)
	run.runner = runnerName
	if errors.Is(attemptCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil &&
		onlyCancellation(run.err) {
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
		if result.ExitCode == 0 && result.FailureKind == "" && ctx.Err() != nil {
			result.FailureKind = workflow.FailureCanceled
		}
		if err := e.deployments.Finish(context.WithoutCancel(ctx), deploymentID, result); err != nil {
			run.err = errors.Join(run.err, fmt.Errorf("finish deployment: %w", err))
		}
	}
	return run, nil
}

func onlyCancellation(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, ErrWorkspaceBusy) {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if !onlyCancellation(child) {
				return false
			}
		}
		return true
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return onlyCancellation(wrapped)
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
