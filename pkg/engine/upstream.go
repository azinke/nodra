package engine

import (
	"fmt"

	"github.com/azinke/nodra/pkg/workflow"
)

// upstreamJob is the state of an ancestor run's job when a trigger job
// started a descendant run. Attempt is the published attempt, or 0.
type upstreamJob struct {
	status  JobStatus
	attempt int
}

// upstreamRuns maps ancestor run IDs to the states of their planned jobs.
// Snapshots are immutable once taken: a trigger job starts its child only
// after its dependencies finished, so the producers a descendant may use
// are already terminal.
type upstreamRuns map[string]map[string]upstreamJob

// with returns a copy of runs extended by the current state of run runID.
func (runs upstreamRuns) with(runID string, statuses map[string]JobStatus, published map[string]int) upstreamRuns {
	extended := make(upstreamRuns, len(runs)+1)
	for id, jobs := range runs {
		extended[id] = jobs
	}
	jobs := make(map[string]upstreamJob, len(statuses))
	for id, status := range statuses {
		jobs[id] = upstreamJob{status: status, attempt: published[id]}
	}
	extended[runID] = jobs
	return extended
}

// resolve returns the attempts whose artifacts job consumes from ancestor
// runs, in declared order. A producer that did not succeed, or whose final
// attempt published no artifacts, fails the consumer, as GitLab cannot fetch
// them either; an absent optional producer is skipped.
func (runs upstreamRuns) resolve(job workflow.Job) ([]JobIdentity, error) {
	if job.Artifacts == nil {
		return nil, nil
	}
	var identities []JobIdentity
	for _, producer := range job.Artifacts.Upstream {
		jobs, ok := runs[producer.RunID]
		if !ok {
			return nil, fmt.Errorf("upstream run %s of artifact producer %q is not an ancestor of this run", producer.RunID, producer.JobID)
		}
		state, ok := jobs[producer.JobID]
		switch {
		case !ok && producer.Optional:
			continue
		case !ok:
			return nil, fmt.Errorf("upstream artifact producer %q is not part of run %s", producer.JobID, producer.RunID)
		case state.status != StatusSuccess:
			return nil, fmt.Errorf("upstream artifact producer %q of run %s finished with status %s; artifacts require success", producer.JobID, producer.RunID, state.status)
		case state.attempt == 0:
			return nil, fmt.Errorf("upstream artifact producer %q of run %s succeeded without publishing artifacts", producer.JobID, producer.RunID)
		}
		identities = append(identities, JobIdentity{RunID: producer.RunID, JobID: producer.JobID, Attempt: state.attempt})
	}
	return identities, nil
}

// checkUpstreamRuns reports, before any job of the run hierarchy starts,
// upstream producers that cannot be honored: those that do not name an
// ancestor of their run, and any in a shared workspace, where a consumer
// would see stale files instead of its producers' published artifacts.
// ancestors holds the IDs of the enclosing runs; a child run without a
// pre-assigned ID cannot be referenced and is recorded as "".
func checkUpstreamRuns(plan *Plan, ancestors []string, runID string, shared bool) []workflow.Diagnostic {
	var diagnostics []workflow.Diagnostic
	for _, planned := range plan.jobs {
		if artifacts := planned.job.Artifacts; artifacts != nil {
			if shared && len(artifacts.Upstream) > 0 {
				diagnostics = append(diagnostics, errorDiagnostic("run.artifacts.upstream",
					"upstream artifacts require isolated workspaces, but jobs share one workspace", planned.job.ID))
				continue
			}
			for _, producer := range artifacts.Upstream {
				if !containsRunID(ancestors, producer.RunID) {
					diagnostics = append(diagnostics, errorDiagnostic("run.artifacts.upstream",
						fmt.Sprintf("upstream artifact producer %q names run %s, which is not an ancestor run", producer.JobID, producer.RunID), planned.job.ID))
				}
			}
		}
		if planned.child != nil {
			childAncestors := append(append([]string(nil), ancestors...), runID)
			diagnostics = append(diagnostics, checkUpstreamRuns(planned.child, childAncestors, planned.job.Trigger.RunID, shared)...)
		}
	}
	return diagnostics
}

func containsRunID(ids []string, id string) bool {
	for _, candidate := range ids {
		if candidate != "" && candidate == id {
			return true
		}
	}
	return false
}
