package engine

import (
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

// RunSnapshot retains a resolved graph and, once available, its terminal result.
// Result diagnostics are deliberately excluded by the recorder: diagnostic
// messages may contain backend configuration or secret bindings.
type RunSnapshot struct {
	Version int          `json:"version"`
	ID      string       `json:"id"`
	Plan    PlanSnapshot `json:"plan"`
	Result  *RunResult   `json:"result,omitempty"`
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
	ID                    string                `json:"id"`
	Description           string                `json:"description,omitempty"`
	Group                 *workflow.Group       `json:"group,omitempty"`
	Dependencies          []workflow.Dependency `json:"dependencies,omitempty"`
	AllowFailure          bool                  `json:"allow_failure,omitempty"`
	AllowFailureExitCodes []int                 `json:"allow_failure_exit_codes,omitempty"`
	Manual                bool                  `json:"manual,omitempty"`
	ManualConfirmation    string                `json:"manual_confirmation,omitempty"`
	Retries               int                   `json:"retries,omitempty"`
	RetryPolicy           *workflow.RetryPolicy `json:"retry_policy,omitempty"`
	Delay                 time.Duration         `json:"delay_ns,omitempty"`
	Interruptible         bool                  `json:"interruptible,omitempty"`
	Backend               string                `json:"backend"`
	Image                 string                `json:"image,omitempty"`
}
