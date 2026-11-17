package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/azinke/nodra/internal/cli/logs"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/spf13/cobra"
)

func (app *application) inspectCommand() *cobra.Command {
	return &cobra.Command{
		Use: "inspect JOB-ID", Short: "Show retained job-attempt details and dependencies",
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
			content, inspectErr := inspectJob(store, args[0])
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

func inspectJob(store storage.Store, id string) (ui.InspectContent, error) {
	var content ui.InspectContent
	record, err := store.Lookup("logs", id, time.Now())
	if err != nil {
		return content, err
	}
	var metadata logs.Metadata
	if err := json.Unmarshal(record.Metadata, &metadata); err != nil {
		return content, fmt.Errorf("decode stored job metadata: %w", err)
	}
	identity := engine.JobIdentity{RunID: metadata.RunID, JobID: metadata.Job, Attempt: metadata.Attempt}
	if metadata.RunID == "" || metadata.Job == "" || metadata.Attempt < 1 || identity.AttemptID() != record.ID {
		return content, fmt.Errorf("invalid stored job metadata")
	}
	snapshot, err := readRunSnapshot(store, metadata.RunID)
	if err != nil {
		return content, fmt.Errorf("load job's stored run: %w", err)
	}
	content.ID, content.RunID, content.Status = record.ID, metadata.RunID, metadata.Status
	content.Attempt = engine.AttemptResult{
		ID: record.ID, Number: metadata.Attempt, ExitCode: metadata.ExitCode, FailureKind: metadata.FailureKind,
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
		for _, job := range snapshot.Result.Jobs {
			if job.JobID != metadata.Job {
				continue
			}
			for _, attempt := range job.Attempts {
				if attempt.ID == record.ID {
					content.Attempt = attempt
					return content, nil
				}
			}
		}
		return content, fmt.Errorf("attempt %s is missing from stored run result", record.ID)
	}
	return content, nil
}
