package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func (app *application) currentGraph(plan *engine.Plan) error {
	snapshot := engine.RunSnapshot{Version: 1, Plan: engine.NewPlanSnapshot(plan)}
	app.outcome.Data = ui.NewGraphContent(snapshot)
	return nil
}

func (app *application) storedGraph(cmd *cobra.Command, id string) error {
	cmd.Annotations["stored-graph"] = "true"
	var ignored []string
	cmd.LocalNonPersistentFlags().VisitAll(func(flag *pflag.Flag) {
		if flag.Changed && flag.Name != "help" {
			ignored = append(ignored, "--"+flag.Name)
		}
	})
	if len(ignored) > 0 {
		app.outcome.Diagnostics = append(app.outcome.Diagnostics, workflow.Diagnostic{
			Severity: workflow.SeverityWarning,
			Code:     "cli.graph.stored_flags",
			Message:  fmt.Sprintf("workflow options %s do not affect a stored graph", strings.Join(ignored, ", ")),
		})
	}
	effective, err := app.configure(cmd)
	if err != nil {
		return err
	}
	store, err := storelocal.Open(effective.Settings.StorageRoot)
	if err != nil {
		return app.failure(err, false)
	}
	snapshot, readErr := readRunSnapshot(store, id)
	err = errors.Join(readErr, store.Close())
	if err != nil {
		invalid := errors.Is(readErr, storage.ErrNotFound) || errors.Is(readErr, storage.ErrAmbiguous) || errors.Is(readErr, storage.ErrInvalidID)
		return app.failure(err, invalid)
	}
	if snapshot.Result != nil {
		app.outcome.Diagnostics = append(app.outcome.Diagnostics, snapshot.Result.Diagnostics...)
	}
	app.outcome.Data = ui.NewGraphContent(snapshot)
	return nil
}

func readRunSnapshot(store storage.Store, id string) (engine.RunSnapshot, error) {
	record, err := store.Lookup("runs", id, time.Now())
	if err != nil {
		return engine.RunSnapshot{}, err
	}
	return readRunSnapshotRecord(store, record)
}

func readRunSnapshotRecord(store storage.Store, record storage.Record) (engine.RunSnapshot, error) {
	var snapshot engine.RunSnapshot
	var content bytes.Buffer
	if err := store.Read(record, &content); err != nil {
		return snapshot, err
	}
	if err := json.Unmarshal(content.Bytes(), &snapshot); err != nil {
		return snapshot, fmt.Errorf("decode stored graph: %w", err)
	}
	if snapshot.Version != 1 || snapshot.ID != record.ID ||
		snapshot.Result != nil && snapshot.Result.ID != record.ID {
		return snapshot, fmt.Errorf("invalid stored graph version or run ID")
	}
	return snapshot, nil
}
