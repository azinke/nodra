package engine

import (
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

// RunSnapshot retains a resolved graph and, once available, its terminal result.
// Result diagnostics are deliberately excluded by the recorder: diagnostic
// messages may contain backend configuration or secret bindings.
type RunSnapshot struct {
	Version              int          `json:"version"`
	ID                   string       `json:"id"`
	Project              string       `json:"project,omitempty"`
	Scope                string       `json:"scope,omitempty"`
	Workflow             string       `json:"workflow,omitempty"`
	Frontend             string       `json:"frontend,omitempty"`
	WorkflowIdentity     string       `json:"workflow_identity,omitempty"`
	ExecutionFingerprint string       `json:"execution_fingerprint,omitempty"`
	RetryOf              string       `json:"retry_of,omitempty"`
	Plan                 PlanSnapshot `json:"plan"`
	Result               *RunResult   `json:"result,omitempty"`
}

// PlanSnapshot is the display-only portion of a resolved engine plan.
type PlanSnapshot struct {
	Name      string                        `json:"name,omitempty"`
	Variables []workflow.VariableDefinition `json:"variables,omitempty"`
	Policies  *workflow.Policies            `json:"policies,omitempty"`
	Jobs      []JobSnapshot                 `json:"jobs"`
}

// JobSnapshot deliberately has no commands, environment, or secret bindings.
type JobSnapshot struct {
	ID            string                `json:"id"`
	Description   string                `json:"description,omitempty"`
	BlockedReason string                `json:"blocked_reason,omitempty"`
	SkipReason    string                `json:"skip_reason,omitempty"`
	Group         *workflow.Group       `json:"group,omitempty"`
	Dependencies  []workflow.Dependency `json:"dependencies,omitempty"`
	// Upstream lists the ancestor-run jobs whose artifacts the job consumes.
	Upstream              []workflow.UpstreamProducer `json:"upstream,omitempty"`
	ProjectArtifacts      []workflow.ProjectArtifact  `json:"project_artifacts,omitempty"`
	PipelineStatus        *workflow.PipelineStatus    `json:"pipeline_status,omitempty"`
	AllowFailure          bool                        `json:"allow_failure,omitempty"`
	AllowFailureExitCodes []int                       `json:"allow_failure_exit_codes,omitempty"`
	Manual                bool                        `json:"manual,omitempty"`
	ManualConfirmation    string                      `json:"manual_confirmation,omitempty"`
	Environment           *workflow.Environment       `json:"environment,omitempty"`
	LinkedEnvironmentStop bool                        `json:"linked_environment_stop,omitempty"`
	Retries               int                         `json:"retries,omitempty"`
	RetryPolicy           *workflow.RetryPolicy       `json:"retry_policy,omitempty"`
	Delay                 time.Duration               `json:"delay_ns,omitempty"`
	Interruptible         bool                        `json:"interruptible,omitempty"`
	Backend               string                      `json:"backend"`
	RunnerFallback        bool                        `json:"runner_fallback,omitempty"`
	Image                 string                      `json:"image,omitempty"`
	ImageOptions          *workflow.ImageOptions      `json:"image_options,omitempty"`
	// Child is the display-only plan of a trigger job's child workflow.
	Child    *PlanSnapshot `json:"child,omitempty"`
	Deferred bool          `json:"deferred,omitempty"`
}

// NewPlanSnapshot captures the display-safe fields of plan, including the
// plans of child workflows started by trigger jobs.
func NewPlanSnapshot(plan *Plan) PlanSnapshot {
	jobs := plan.Jobs()
	policies := plan.Policies()
	var policySnapshot *workflow.Policies
	if policies != (workflow.Policies{}) {
		policySnapshot = &policies
	}
	snapshot := PlanSnapshot{
		Name: plan.Name(), Variables: plan.Variables(), Policies: policySnapshot, Jobs: make([]JobSnapshot, 0, len(jobs)),
	}
	for _, planned := range jobs {
		job := planned.Job()
		item := JobSnapshot{
			LinkedEnvironmentStop: plan.linkedEnvironmentStops[job.ID],
			ID:                    job.ID, Description: job.Description, BlockedReason: planned.blockedReason, SkipReason: job.SkipReason, Group: job.Group, Dependencies: job.Dependencies,
			AllowFailure: job.AllowFailure, AllowFailureExitCodes: job.AllowFailureExitCodes,
			Manual: job.Manual, ManualConfirmation: job.ManualConfirmation, Environment: job.Environment, Retries: job.Retries,
			RetryPolicy: job.RetryPolicy, Delay: job.Delay, Interruptible: job.Interruptible,
			Backend: planned.Backend(), RunnerFallback: planned.Fallback(), Image: job.Action.Image, ImageOptions: job.Action.ImageOptions, PipelineStatus: job.PipelineStatus,
		}
		if job.Artifacts != nil {
			item.Upstream = job.Artifacts.Upstream
			item.ProjectArtifacts = job.Artifacts.Projects
		}
		if child := planned.Child(); child != nil {
			childSnapshot := NewPlanSnapshot(child)
			item.Child = &childSnapshot
		}
		item.Deferred = job.Trigger != nil && job.Trigger.Source != nil
		snapshot.Jobs = append(snapshot.Jobs, item)
	}
	return snapshot
}
