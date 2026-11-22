package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/cli/logs"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/spf13/cobra"
)

type comparedJob struct {
	Path     []string         `json:"path"`
	Status   engine.JobStatus `json:"status"`
	Duration *time.Duration   `json:"duration_ns,omitempty"`
	Attempts int              `json:"attempts"`
	ExitCode *int             `json:"exit_code,omitempty"`
}

// comparisonJobs uses the final child invocation for membership and status.
// Measurements for a surviving path include every actual attempt in this root
// run, including earlier invocations of the same trigger. Replaced child-only
// paths are omitted rather than appearing as stale final results.
func comparisonJobs(run engine.RunResult) map[string]comparedJob {
	type measurement struct {
		attempts int
		duration time.Duration
	}
	measurements := make(map[string]measurement)
	var collect func(engine.RunResult, []string) map[string]comparedJob
	collect = func(run engine.RunResult, prefix []string) map[string]comparedJob {
		jobs := make(map[string]comparedJob)
		for _, job := range run.Jobs {
			path := append(slices.Clone(prefix), job.JobID)
			encoded, _ := json.Marshal(path)
			key := string(encoded)
			entry := comparedJob{Path: path, Status: job.Status}
			measured := measurements[key]
			measured.attempts += len(job.Attempts)
			for _, attempt := range job.Attempts {
				measured.duration += attempt.Duration
			}
			measurements[key] = measured
			if len(job.Attempts) > 0 {
				entry.ExitCode = &job.Attempts[len(job.Attempts)-1].ExitCode
			}
			jobs[key] = entry
		}
		latestChildren := make(map[string]map[string]comparedJob)
		for _, child := range run.Children {
			latestChildren[child.ParentJobID] = collect(child, append(slices.Clone(prefix), child.ParentJobID))
		}
		for _, child := range latestChildren {
			for key, entry := range child {
				jobs[key] = entry
			}
		}
		return jobs
	}
	jobs := collect(run, nil)
	for key, entry := range jobs {
		measured := measurements[key]
		entry.Attempts = measured.attempts
		if measured.attempts > 0 {
			duration := measured.duration
			entry.Duration = &duration
		}
		jobs[key] = entry
	}
	return jobs
}

type jobDifference struct {
	Path  []string       `json:"path"`
	From  *comparedJob   `json:"from,omitempty"`
	To    *comparedJob   `json:"to,omitempty"`
	Delta *time.Duration `json:"delta_ns,omitempty"`
}

type runDiff struct {
	From        string            `json:"from"`
	To          string            `json:"to"`
	FromOutcome engine.RunOutcome `json:"from_outcome"`
	ToOutcome   engine.RunOutcome `json:"to_outcome"`
	SameContext bool              `json:"same_context"`
	Jobs        []jobDifference   `json:"jobs"`
}

func matchingRunContext(a, b engine.RunSnapshot) bool {
	return a.Scope != "" && a.Scope == b.Scope && a.ExecutionFingerprint != "" && a.ExecutionFingerprint == b.ExecutionFingerprint
}

func diffRuns(a, b engine.RunSnapshot) runDiff {
	comparison := runDiff{
		From: a.ID, To: b.ID, FromOutcome: a.Result.Outcome, ToOutcome: b.Result.Outcome,
		SameContext: matchingRunContext(a, b), Jobs: []jobDifference{},
	}
	from, to := comparisonJobs(*a.Result), comparisonJobs(*b.Result)
	for key, previous := range from {
		current, exists := to[key]
		entry := jobDifference{Path: previous.Path, From: &previous}
		if exists {
			entry.To = &current
			if previous.Duration != nil && current.Duration != nil {
				delta := *current.Duration - *previous.Duration
				entry.Delta = &delta
			}
			delete(to, key)
		}
		comparison.Jobs = append(comparison.Jobs, entry)
	}
	for _, current := range to {
		comparison.Jobs = append(comparison.Jobs, jobDifference{Path: current.Path, To: &current})
	}
	slices.SortFunc(comparison.Jobs, func(a, b jobDifference) int { return slices.Compare(a.Path, b.Path) })
	return comparison
}

func (app *application) runsDiffCommand() *cobra.Command {
	return &cobra.Command{
		Use: "diff FROM TO", Short: "Compare job outcomes and timing in two retained runs", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			store, err := app.openLogStore(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			a, aErr := readRunSnapshot(store, args[0])
			b, bErr := readRunSnapshot(store, args[1])
			if err := errors.Join(aErr, bErr, store.Close()); err != nil {
				return app.failure(err, true)
			}
			if a.Result == nil || b.Result == nil {
				return app.failure(errors.New("both runs must have finished"), true)
			}
			diff := diffRuns(a, b)
			app.outcome.Data = ui.TextResult{Data: diff, Write: func(w io.Writer) error {
				contextText := "different or unknown execution context"
				if diff.SameContext {
					contextText = "matching execution context"
				}
				if _, err := fmt.Fprintf(w, "%s (%s) → %s (%s) · %s\n", diff.From, safeRunField(string(diff.FromOutcome)), diff.To, safeRunField(string(diff.ToOutcome)), contextText); err != nil {
					return err
				}
				for _, item := range diff.Jobs {
					duration := ""
					if item.Delta != nil {
						duration = fmt.Sprintf(" · %s change", item.Delta.Round(time.Millisecond))
					}
					from, to := "absent", "absent"
					if item.From != nil {
						from = string(item.From.Status)
					}
					if item.To != nil {
						to = string(item.To.Status)
					}
					if _, err := fmt.Fprintf(w, "%s: %s → %s%s\n", safeRunField(strings.Join(item.Path, " / ")), safeRunField(from), safeRunField(to), duration); err != nil {
						return err
					}
				}
				return nil
			}}
			return nil
		},
	}
}

type jobTrend struct {
	Path   []string      `json:"path"`
	Passed int           `json:"passed"`
	Failed int           `json:"failed"`
	Min    time.Duration `json:"min_ns"`
	Max    time.Duration `json:"max_ns"`
	Mean   time.Duration `json:"mean_ns"`
	Flaky  bool          `json:"flaky"`
	sum    float64
}

type runTrends struct {
	Reference string     `json:"reference"`
	Runs      int        `json:"runs"`
	Jobs      []jobTrend `json:"jobs"`
}

func (app *application) runsTrendsCommand() *cobra.Command {
	command := &cobra.Command{
		Use: "trends RUN-ID", Short: "Summarize timing and mixed outcomes for comparable runs", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			limit, _ := cmd.Flags().GetInt("limit")
			if limit < 1 || limit > 1000 {
				return app.failure(errors.New("--limit must be between 1 and 1000"), true)
			}
			store, err := app.openLogStore(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			trends, err := collectTrends(store, args[0], limit)
			if err := errors.Join(err, store.Close()); err != nil {
				return app.failure(err, true)
			}
			app.outcome.Data = ui.TextResult{Data: trends, Write: func(w io.Writer) error {
				if _, err := fmt.Fprintf(w, "%d comparable run(s) for %s\n", trends.Runs, trends.Reference); err != nil {
					return err
				}
				for _, job := range trends.Jobs {
					mixed := ""
					if job.Flaky {
						mixed = " · mixed outcomes"
					}
					if _, err := fmt.Fprintf(w, "%s: %d passed, %d failed · mean %s (%s–%s)%s\n",
						safeRunField(strings.Join(job.Path, " / ")), job.Passed, job.Failed,
						job.Mean.Round(time.Millisecond), job.Min.Round(time.Millisecond), job.Max.Round(time.Millisecond), mixed); err != nil {
						return err
					}
				}
				return nil
			}}
			return nil
		},
	}
	command.Flags().Int("limit", 20, "Maximum comparable runs, newest first")
	return command
}

func collectTrends(store *storelocal.Store, id string, limit int) (runTrends, error) {
	reference, err := readRunSnapshot(store, id)
	if err != nil {
		return runTrends{}, err
	}
	if reference.Result == nil || reference.ExecutionFingerprint == "" || reference.Scope == "" {
		return runTrends{}, errors.New("reference must be a finished run with a known execution context")
	}
	records, err := store.List("runs", time.Now())
	if err != nil {
		return runTrends{}, err
	}
	trend := runTrends{Reference: reference.ID, Jobs: []jobTrend{}}
	jobs := make(map[string]*jobTrend)
	for _, record := range records {
		if trend.Runs >= limit {
			break
		}
		var metadata logs.RunRecordMetadata
		if len(record.Metadata) > 0 && json.Unmarshal(record.Metadata, &metadata) == nil &&
			(metadata.Scope != "" && metadata.Scope != reference.Scope || metadata.WorkflowIdentity != "" && metadata.WorkflowIdentity != reference.WorkflowIdentity ||
				metadata.ExecutionFingerprint != "" && metadata.ExecutionFingerprint != reference.ExecutionFingerprint) {
			continue
		}
		snapshot, err := readRunSnapshotRecord(store, record)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return runTrends{}, err
		}
		if snapshot.Result == nil || !matchingRunContext(reference, snapshot) ||
			(snapshot.Result.Outcome != engine.OutcomeSuccess && snapshot.Result.Outcome != engine.OutcomeFailed) {
			continue
		}
		trend.Runs++
		for key, job := range comparisonJobs(*snapshot.Result) {
			if job.Duration == nil || (job.Status != engine.StatusSuccess && job.Status != engine.StatusFailed) {
				continue
			}
			entry := jobs[key]
			if entry == nil {
				entry = &jobTrend{Path: job.Path, Min: *job.Duration, Max: *job.Duration}
				jobs[key] = entry
			}
			entry.Min = min(entry.Min, *job.Duration)
			entry.Max = max(entry.Max, *job.Duration)
			entry.sum += float64(*job.Duration)
			if job.Status == engine.StatusSuccess {
				entry.Passed++
			} else {
				entry.Failed++
			}
		}
	}
	for _, job := range jobs {
		job.Mean = time.Duration(job.sum / float64(job.Passed+job.Failed))
		job.Flaky = job.Passed > 0 && job.Failed > 0
		trend.Jobs = append(trend.Jobs, *job)
	}
	slices.SortFunc(trend.Jobs, func(a, b jobTrend) int { return slices.Compare(a.Path, b.Path) })
	return trend, nil
}
