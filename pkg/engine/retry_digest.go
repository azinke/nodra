package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/azinke/nodra/pkg/workflow"
)

// executionDigest checks dynamic child plans as well as static children. The
// CLI separately authenticates the source configuration and execution context.
func executionDigest(plan *Plan, options RunOptions) (string, error) {
	type entry struct {
		Job        workflow.Job
		Backend    string
		Runner     string
		Candidates []string
		Fallback   bool `json:",omitempty"`
		Grants     any
		Child      any
	}
	type digestPlan struct {
		Name      string
		Variables []workflow.VariableDefinition
		Policies  workflow.Policies
		Jobs      []entry
	}
	var capture func(*Plan) *digestPlan
	capture = func(plan *Plan) *digestPlan {
		if plan == nil {
			return nil
		}
		result := &digestPlan{Name: plan.name, Variables: plan.variables, Policies: plan.policies, Jobs: make([]entry, 0, len(plan.jobs))}
		for _, planned := range plan.jobs {
			// Plans are immutable during execution. Copy only the Trigger that
			// we normalize; command arguments and environments remain read-only.
			job := planned.job
			if job.Trigger != nil {
				trigger := *job.Trigger
				trigger.RunID, trigger.Workflow = "", nil
				job.Trigger = &trigger
			}
			result.Jobs = append(result.Jobs, entry{job, planned.backend, planned.runner, planned.candidates, planned.fallback, planned.grants, capture(planned.child)})
		}
		return result
	}
	data, err := json.Marshal(capture(plan))
	if err != nil {
		return "", fmt.Errorf("fingerprint execution plan: %w", err)
	}
	var runIDs []string
	if options.root != nil {
		// Snapshot identities while holding the tree lock, then normalize
		// outside it so hashing never blocks concurrent child registration.
		options.root.mu.Lock()
		for id := range options.root.runIDs {
			runIDs = append(runIDs, id)
		}
		options.root.mu.Unlock()
	}
	data = NormalizeRunIDs(data, runIDs)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
