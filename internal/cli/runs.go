package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/spf13/cobra"
)

type runSummary struct {
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
	Status  string    `json:"status"`
}

func (app *application) runsCommand() *cobra.Command {
	return &cobra.Command{
		Use: "runs", Short: "List retained runs, newest first", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			store, err := app.openLogStore(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			records, err := store.List("runs", time.Now())
			summaries := make([]runSummary, 0, len(records))
			if err == nil {
				for _, record := range records {
					var content bytes.Buffer
					readErr := store.Read(record, &content)
					if errors.Is(readErr, storage.ErrNotFound) {
						// A running snapshot can be replaced between List and Read.
						record, readErr = store.Lookup("runs", record.ID, time.Now())
						if readErr == nil {
							content.Reset()
							readErr = store.Read(record, &content)
						}
						// Expiration, pruning or another replacement can race the listing.
						if errors.Is(readErr, storage.ErrNotFound) {
							continue
						}
					}
					if readErr != nil {
						err = readErr
						break
					}
					var snapshot storage.RunSnapshot
					if readErr = json.Unmarshal(content.Bytes(), &snapshot); readErr != nil {
						err = fmt.Errorf("decode stored run %s: %w", record.ID, readErr)
						break
					}
					if snapshot.Version != 1 || snapshot.ID != record.ID ||
						snapshot.Result != nil && snapshot.Result.ID != record.ID {
						err = fmt.Errorf("invalid stored run version or ID: %s", record.ID)
						break
					}
					status := "incomplete"
					if snapshot.Result != nil {
						switch snapshot.Result.Outcome {
						case engine.OutcomeSuccess, engine.OutcomeFailed, engine.OutcomeCanceled, engine.OutcomeIncomplete:
						default:
							err = fmt.Errorf("invalid stored run outcome: %s", record.ID)
							break
						}
						if err != nil {
							break
						}
						status = strings.ToLower(string(snapshot.Result.Outcome))
					}
					summaries = append(summaries, runSummary{ID: record.ID, Created: record.Created, Status: status})
				}
			}
			if err = errors.Join(err, store.Close()); err != nil {
				return app.failure(err, false)
			}
			if effective.Settings.Format == "json" {
				app.outcome.Data = summaries
				return nil
			}
			copySummaries := func(output io.Writer) error {
				table := tabwriter.NewWriter(output, 0, 0, 2, ' ', 0)
				if _, err := fmt.Fprintln(table, "RUN ID\tSTARTED\tSTATUS"); err != nil {
					return err
				}
				for _, summary := range summaries {
					if _, err := fmt.Fprintf(table, "%s\t%s\t%s\n", summary.ID, summary.Created.UTC().Format(time.RFC3339), summary.Status); err != nil {
						return err
					}
				}
				return table.Flush()
			}
			page := !effective.Settings.NonInteractive && ui.IsTerminal(app.options.Stdin) && ui.IsTerminal(app.options.Stdout)
			app.outcome.Data = ui.LogContent{Copy: func(output io.Writer) error {
				if page {
					return ui.Page(cmd.Context(), app.options.Stdin, app.options.Stdout, app.options.Stderr, copySummaries)
				}
				return copySummaries(output)
			}}
			return nil
		},
	}
}
