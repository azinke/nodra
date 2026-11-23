package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/azinke/nodra/pkg/workflow"
)

// PipelineStatusProvider reads a remote project's default-branch pipeline.
// Implementations may wait for an in-progress pipeline and must allow
// concurrent calls. Only success, failure, skip, cancellation and manual
// approval are valid returned outcomes.
type PipelineStatusProvider interface {
	ResolvePipelineStatus(context.Context, workflow.PipelineStatus) (JobStatus, error)
}

func (e *engine) executePipelineStatus(ctx context.Context, job workflow.Job) attemptRun {
	statusContext := ctx
	if job.Action.Timeout > 0 {
		var cancel context.CancelFunc
		statusContext, cancel = context.WithTimeout(ctx, job.Action.Timeout)
		defer cancel()
	}
	status, err := e.pipelineStatuses.ResolvePipelineStatus(statusContext, *job.PipelineStatus)
	if err != nil {
		if ctx.Err() != nil {
			return attemptRun{err: ctx.Err()}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return attemptRun{result: JobResult{FailureKind: workflow.FailureJobTimeout}}
		}
		return attemptRun{result: JobResult{FailureKind: workflow.FailureRunnerSystem}, warnings: []string{err.Error()}}
	}
	switch status {
	case StatusSuccess, StatusSkipped, StatusCanceled, StatusManual:
		return attemptRun{result: JobResult{pipelineStatus: status}}
	case StatusFailed:
		return attemptRun{result: JobResult{ExitCode: 1, FailureKind: workflow.FailureScript}}
	default:
		return attemptRun{result: JobResult{FailureKind: workflow.FailureRunnerSystem},
			warnings: []string{fmt.Sprintf("pipeline status provider returned unsupported outcome %q", status)}}
	}
}
