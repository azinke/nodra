package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/azinke/nodra/internal/cli/logs"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/spf13/cobra"
)

func (app *application) inspectCommand() *cobra.Command {
	return &cobra.Command{
		Use: "inspect ATTEMPT-ID", Short: "Show retained job-attempt details and dependencies",
		Args:    cobra.ExactArgs(1),
		Example: "  nod inspect 1a2b3c4d\n  nod inspect 1a2b3c4d --format json",
		RunE: func(cmd *cobra.Command, args []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			store, err := storelocal.Open(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			content, inspectErr := inspectJob(cmd.Context(), store, args[0])
			if err := errors.Join(inspectErr, store.Close()); err != nil {
				invalid := errors.Is(inspectErr, storage.ErrNotFound) ||
					errors.Is(inspectErr, storage.ErrAmbiguous) || errors.Is(inspectErr, storage.ErrInvalidID)
				return app.failure(err, invalid)
			}
			app.outcome.Data = content
			return nil
		},
	}
}

func inspectJob(ctx context.Context, store storage.Store, id string) (ui.InspectContent, error) {
	content := ui.InspectContent{Artifacts: []ui.ArtifactFile{}}
	metadata, err := readJobMetadata(store, id)
	if err != nil {
		return content, err
	}
	rootRunID := metadata.RootRunID
	if rootRunID == "" {
		rootRunID = metadata.RunID
	}
	snapshot, err := readRunSnapshot(store, rootRunID)
	if errors.Is(err, storage.ErrNotFound) && metadata.RootRunID == "" {
		snapshot, metadata.RunPath, err = findRetainedRun(store, metadata.RunID)
	}
	if err != nil {
		return content, fmt.Errorf("load job's stored run: %w", err)
	}
	id = (engine.JobIdentity{RunID: metadata.RunID, JobID: metadata.Job, Attempt: metadata.Attempt}).AttemptID()
	content.ID, content.RunID, content.Status = id, metadata.RunID, metadata.Status
	content.Attempt = engine.AttemptResult{
		ID: id, Number: metadata.Attempt, ExitCode: metadata.ExitCode, FailureKind: metadata.FailureKind,
	}
	plan := snapshot.Plan
	parentResult := snapshot.Result
	for index, parentJobID := range metadata.RunPath {
		var child *engine.PlanSnapshot
		for i := range plan.Jobs {
			if plan.Jobs[i].ID == parentJobID {
				child = plan.Jobs[i].Child
				break
			}
		}
		var childResult *engine.RunResult
		if parentResult != nil {
			childResult = childRunForPath(parentResult, parentJobID, metadata.RunID, index == len(metadata.RunPath)-1)
		}
		if child == nil && childResult != nil {
			fallback := planFromResult(childResult)
			child = &fallback
		}
		if child == nil {
			return content, fmt.Errorf("child plan for trigger job %q is missing from stored run", parentJobID)
		}
		plan = *child
		parentResult = childResult
	}
	if metadata.RunID != snapshot.ID && len(metadata.RunPath) == 0 {
		return content, fmt.Errorf("child run path is missing from stored job metadata")
	}
	found := false
	for _, job := range plan.Jobs {
		if job.ID == metadata.Job {
			content.Job = job
			found = true
			break
		}
	}
	if !found {
		return content, fmt.Errorf("job %q is missing from stored run plan", metadata.Job)
	}
	if snapshot.Result != nil {
		runResult := findRunResult(snapshot.Result, metadata.RunID)
		if runResult == nil {
			return content, fmt.Errorf("run %s is missing from stored run result", metadata.RunID)
		}
		foundAttempt := false
		for _, job := range runResult.Jobs {
			if job.JobID != metadata.Job {
				continue
			}
			for _, attempt := range job.Attempts {
				if attempt.ID == id {
					content.Attempt = attempt
					foundAttempt = true
					break
				}
			}
			break
		}
		if !foundAttempt {
			return content, fmt.Errorf("attempt %s is missing from stored run result", id)
		}
	}
	if metadata.ArtifactScope == "" {
		return content, nil
	}
	stored, err := artifact.Load(ctx, store, metadata.ArtifactScope, artifact.Identity{
		RunID: metadata.RunID, JobID: metadata.Job, Attempt: metadata.Attempt,
	})
	if errors.Is(err, storage.ErrNotFound) {
		return content, nil
	}
	if err != nil {
		return content, fmt.Errorf("load job artifacts: %w", err)
	}
	content.ArtifactManifestRetained = true
	paths := stored.Paths()
	content.Artifacts = make([]ui.ArtifactFile, 0, len(paths))
	for _, path := range paths {
		size, ok := stored.Size(path)
		if !ok {
			return content, fmt.Errorf("artifact %q is missing its size", path)
		}
		content.Artifacts = append(content.Artifacts, ui.ArtifactFile{Path: path, Size: size, Symlink: stored.Symlink(path)})
	}
	return content, nil
}

func findRunResult(result *engine.RunResult, id string) *engine.RunResult {
	if result == nil {
		return nil
	}
	if result.ID == id {
		return result
	}
	for i := range result.Children {
		if found := findRunResult(&result.Children[i], id); found != nil {
			return found
		}
	}
	return nil
}

func childRunForPath(parent *engine.RunResult, parentJobID, targetRunID string, last bool) *engine.RunResult {
	for i := range parent.Children {
		child := &parent.Children[i]
		if child.ParentJobID != parentJobID {
			continue
		}
		if last && child.ID == targetRunID || !last && findRunResult(child, targetRunID) != nil {
			return child
		}
	}
	return nil
}

func planFromResult(result *engine.RunResult) engine.PlanSnapshot {
	plan := engine.PlanSnapshot{Jobs: make([]engine.JobSnapshot, 0, len(result.Jobs))}
	for _, job := range result.Jobs {
		plan.Jobs = append(plan.Jobs, engine.JobSnapshot{
			ID: job.JobID, Description: job.Description, ManualConfirmation: job.ManualConfirmation,
		})
	}
	return plan
}

func findRetainedRun(store storage.Store, runID string) (engine.RunSnapshot, []string, error) {
	lister, ok := store.(interface {
		List(string, time.Time) ([]storage.Record, error)
	})
	if !ok {
		return engine.RunSnapshot{}, nil, storage.ErrNotFound
	}
	records, err := lister.List("runs", time.Now())
	if err != nil {
		return engine.RunSnapshot{}, nil, err
	}
	for _, record := range records {
		snapshot, err := readRunSnapshotRecord(store, record)
		if err != nil {
			return engine.RunSnapshot{}, nil, fmt.Errorf("search retained runs: %w", err)
		}
		if snapshot.Result == nil {
			continue
		}
		lineage, ok := runLineage(snapshot.Result, runID)
		if !ok {
			continue
		}
		path := make([]string, 0, len(lineage)-1)
		for _, run := range lineage[1:] {
			path = append(path, run.ParentJobID)
		}
		return snapshot, path, nil
	}
	return engine.RunSnapshot{}, nil, storage.ErrNotFound
}

func runLineage(result *engine.RunResult, id string) ([]*engine.RunResult, bool) {
	if result.ID == id {
		return []*engine.RunResult{result}, true
	}
	for i := range result.Children {
		if lineage, ok := runLineage(&result.Children[i], id); ok {
			return append([]*engine.RunResult{result}, lineage...), true
		}
	}
	return nil, false
}

func readJobMetadata(store storage.Store, id string) (logs.Metadata, error) {
	var metadata logs.Metadata
	record, err := store.Lookup("logs", id, time.Now())
	if err != nil {
		return metadata, err
	}
	if err := json.Unmarshal(record.Metadata, &metadata); err != nil {
		return metadata, fmt.Errorf("decode stored job metadata: %w", err)
	}
	identity := engine.JobIdentity{RunID: metadata.RunID, JobID: metadata.Job, Attempt: metadata.Attempt}
	if metadata.RunID == "" || metadata.Job == "" || metadata.Attempt < 1 || identity.AttemptID() != record.ID {
		return metadata, fmt.Errorf("invalid stored job metadata")
	}
	if metadata.RootRunID != "" && !workflow.ValidRunID(metadata.RootRunID) {
		return metadata, fmt.Errorf("invalid stored job root run ID")
	}
	for _, parentJobID := range metadata.RunPath {
		if parentJobID == "" {
			return metadata, fmt.Errorf("invalid stored job run path")
		}
	}
	return metadata, nil
}
