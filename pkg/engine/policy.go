package engine

import "github.com/azinke/nodra/pkg/workflow"

type JobStatus string

const (
	StatusPending  JobStatus = "pending"
	StatusRunning  JobStatus = "running"
	StatusSuccess  JobStatus = "success"
	StatusReused   JobStatus = "reused"
	StatusFailed   JobStatus = "failed"
	StatusSkipped  JobStatus = "skipped"
	StatusCanceled JobStatus = "canceled"
	StatusManual   JobStatus = "manual"
	StatusBlocked  JobStatus = "blocked"
)

func (status JobStatus) Terminal() bool {
	switch status {
	case StatusSuccess, StatusReused, StatusFailed, StatusSkipped, StatusCanceled, StatusManual, StatusBlocked:
		return true
	default:
		return false
	}
}

// DependencySatisfied applies the engine's predecessor outcome truth table.
func DependencySatisfied(condition workflow.Condition, status JobStatus, allowFailure bool) bool {
	switch condition {
	case workflow.OnSuccess:
		return status == StatusSuccess || status == StatusReused || (status == StatusFailed && allowFailure) ||
			(status == StatusManual && allowFailure)
	case workflow.OnSuccessOrSkipped:
		return status == StatusSkipped || DependencySatisfied(workflow.OnSuccess, status, allowFailure)
	case workflow.OnFailure:
		return status == StatusFailed && !allowFailure
	case workflow.Always:
		return status.Terminal()
	default:
		return false
	}
}

type RunOutcome string

const (
	OutcomeSuccess    RunOutcome = "success"
	OutcomeFailed     RunOutcome = "failed"
	OutcomeIncomplete RunOutcome = "incomplete"
	OutcomeCanceled   RunOutcome = "canceled"
)
