package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/spf13/cobra"
)

func (app *application) currentGraph(plan *engine.Plan) error {
	snapshot := storage.RunSnapshot{Version: 1, Plan: storage.PlanSnapshot{
		Name: plan.Name(), Variables: plan.Variables(), Jobs: make([]storage.JobSnapshot, 0, len(plan.Jobs())),
	}}
	for _, planned := range plan.Jobs() {
		job := planned.Job()
		snapshot.Plan.Jobs = append(snapshot.Plan.Jobs, storage.JobSnapshot{
			ID: job.ID, Description: job.Description, Group: job.Group, Dependencies: job.Dependencies, AllowFailure: job.AllowFailure,
			Manual: job.Manual, Backend: planned.Backend(),
		})
	}
	app.outcome.Data = ui.GraphContent(snapshot)
	return nil
}

func (app *application) storedGraph(cmd *cobra.Command, id string) error {
	effective, err := app.configure(cmd)
	if err != nil {
		return err
	}
	store, err := app.openLogStore(effective.Settings.StorageRoot)
	if err != nil {
		return app.failure(err, false)
	}
	record, lookupErr := store.Lookup("runs", id, time.Now())
	if lookupErr != nil {
		invalid := errors.Is(lookupErr, storage.ErrNotFound) || errors.Is(lookupErr, storage.ErrAmbiguous) || errors.Is(lookupErr, storage.ErrInvalidID)
		return app.failure(errors.Join(lookupErr, store.Close()), invalid)
	}
	var content bytes.Buffer
	if err := errors.Join(store.Read(record, &content), store.Close()); err != nil {
		return app.failure(err, false)
	}
	var snapshot storage.RunSnapshot
	if err := json.Unmarshal(content.Bytes(), &snapshot); err != nil {
		return app.failure(fmt.Errorf("decode stored graph: %w", err), false)
	}
	if snapshot.Version != 1 || snapshot.ID != record.ID {
		return app.failure(fmt.Errorf("invalid stored graph version or run ID"), false)
	}
	app.outcome.Data = ui.GraphContent(snapshot)
	return nil
}
