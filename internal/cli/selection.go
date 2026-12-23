package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/spf13/cobra"
)

func hasJobSelectionFlags(cmd *cobra.Command) bool {
	request, _ := selectionRequest(cmd, engine.PlanRequest{})
	return len(request.Stages)+len(request.JobPatterns)+len(request.JobRegexps)+
		len(request.ExcludeJobs)+len(request.From)+len(request.Until) != 0
}

func selectionRequest(cmd *cobra.Command, request engine.PlanRequest) (engine.PlanRequest, error) {
	for _, item := range []struct {
		name   string
		target *[]string
	}{
		{"stage", &request.Stages}, {"job-pattern", &request.JobPatterns}, {"job-regex", &request.JobRegexps},
		{"exclude", &request.ExcludeJobs}, {"from", &request.From}, {"until", &request.Until},
	} {
		if cmd.Flags().Lookup(item.name) == nil {
			continue
		}
		value, err := cmd.Flags().GetStringArray(item.name)
		if err != nil {
			return request, err
		}
		*item.target = value
	}
	return request, nil
}

// reuseFingerprintPlan recreates the source run's complete selection, so the
// existing authenticated context check remains exact even for a focused rerun.
func reuseFingerprintPlan(ctx context.Context, runner engine.Engine, request engine.PlanRequest, store storage.Store, sourceID string) (*engine.Plan, error) {
	source, err := readRunSnapshot(store, sourceID)
	if err != nil {
		return nil, fmt.Errorf("read reuse source: %w", err)
	}
	request, err = recordedPlanRequest(request, source)
	if err != nil {
		return nil, err
	}
	planned, err := runner.Plan(ctx, request)
	if err != nil {
		return nil, err
	}
	if planned.Plan == nil || diagnosticErrors(planned.Diagnostics) {
		return nil, errors.New("source run plan cannot be reproduced from the current workflow")
	}
	return planned.Plan, nil
}

func recordedPlanRequest(request engine.PlanRequest, source engine.RunSnapshot) (engine.PlanRequest, error) {
	if len(source.Plan.Jobs) == 0 {
		return request, errors.New("source run has no planned jobs")
	}
	request.Jobs = make([]string, 0, len(source.Plan.Jobs))
	for _, job := range source.Plan.Jobs {
		request.Jobs = append(request.Jobs, job.ID)
	}
	request.Stages, request.JobPatterns, request.JobRegexps, request.ExcludeJobs, request.From, request.Until = nil, nil, nil, nil, nil, nil
	return request, nil
}

func readEnvironmentStopSource(root, id string) (engine.RunSnapshot, error) {
	store, err := storelocal.Open(root)
	if err != nil {
		return engine.RunSnapshot{}, err
	}
	source, err := readRunSnapshot(store, id)
	return source, errors.Join(err, store.Close())
}

func reuseState(snapshot engine.RunSnapshot, plan *engine.Plan, rerun []string) (*engine.RetryState, error) {
	state, err := retryState(snapshot)
	if err != nil {
		return nil, err
	}
	force := make(map[string]bool)
	for _, id := range rerun {
		if force[id] {
			return nil, fmt.Errorf("job %q was requested for rerun more than once", id)
		}
		force[id] = true
	}
	if len(force) == 0 {
		return nil, errors.New("--reuse-from requires --rerun JOB or --no-deps with explicit job names")
	}
	byID := make(map[string]engine.RetryJob)
	for _, job := range state.Jobs {
		byID[job.JobID] = job
	}
	state.Jobs = nil
	children := make(map[string]*engine.RetryState)
	for _, planned := range plan.Jobs() {
		job := planned.Job()
		retained, ok := byID[job.ID]
		if !ok {
			return nil, fmt.Errorf("reuse source has no result for selected job %q", job.ID)
		}
		forced := force[job.ID]
		if forced {
			delete(force, job.ID)
			retained.Status = engine.StatusFailed
			retained.Tests = nil
			retained.ArtifactsPublished, retained.ArtifactRunID, retained.Attempt = false, "", 0
		} else if retained.Status == engine.StatusSkipped {
			// Evaluate the job again: keeping an outdated skip could let later
			// stages run before it.
			retained.Status = engine.StatusFailed
		} else if retained.Status != engine.StatusSuccess && retained.Status != engine.StatusReused {
			return nil, fmt.Errorf("selected job %q did not succeed in reuse source; include it with --rerun", job.ID)
		}
		state.Jobs = append(state.Jobs, retained)
		if child := state.Children[job.ID]; child != nil && !forced {
			children[job.ID] = child
		}
	}
	for id := range force {
		return nil, fmt.Errorf("rerun job %q is not in the selected plan", id)
	}
	state.Children = children
	return state, nil
}

func reuseOptions(cmd *cobra.Command, request engine.PlanRequest) (string, []string, error) {
	source, err := cmd.Flags().GetString("reuse-from")
	if err != nil {
		return "", nil, err
	}
	rerun, err := cmd.Flags().GetStringArray("rerun")
	if err != nil {
		return "", nil, err
	}
	noDeps, err := cmd.Flags().GetBool("no-deps")
	if err != nil {
		return "", nil, err
	}
	if noDeps {
		if len(request.Jobs) == 0 || len(request.Stages)+len(request.JobPatterns)+len(request.JobRegexps)+len(request.From)+len(request.Until) != 0 {
			return "", nil, errors.New("--no-deps requires explicit job names and cannot combine stage, pattern or range selectors")
		}
		rerun = append(rerun, request.Jobs...)
	}
	if source == "" && (len(rerun) != 0 || noDeps) {
		return "", nil, errors.New("--rerun and --no-deps require --reuse-from RUN-ID")
	}
	return source, rerun, nil
}
