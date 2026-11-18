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
			store, err := app.openLogStore(effective.Settings.StorageRoot)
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
	snapshot, err := readRunSnapshot(store, metadata.RunID)
	if err != nil {
		return content, fmt.Errorf("load job's stored run: %w", err)
	}
	id = (engine.JobIdentity{RunID: metadata.RunID, JobID: metadata.Job, Attempt: metadata.Attempt}).AttemptID()
	content.ID, content.RunID, content.Status = id, metadata.RunID, metadata.Status
	content.Attempt = engine.AttemptResult{
		ID: id, Number: metadata.Attempt, ExitCode: metadata.ExitCode, FailureKind: metadata.FailureKind,
	}
	found := false
	for _, job := range snapshot.Plan.Jobs {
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
		foundAttempt := false
		for _, job := range snapshot.Result.Jobs {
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
		content.Artifacts = append(content.Artifacts, ui.ArtifactFile{Path: path, Size: size})
	}
	return content, nil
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
	return metadata, nil
}
