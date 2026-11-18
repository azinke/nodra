package cli

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/spf13/cobra"
)

func (app *application) openLogStore(root string) (*storelocal.Store, error) {
	store, err := storelocal.Open(root)
	if err != nil {
		return nil, err
	}
	if err := store.Prune(time.Now()); err != nil {
		return nil, errors.Join(err, store.Close())
	}
	return store, nil
}

func (app *application) logCommand() *cobra.Command {
	command := &cobra.Command{Use: "log", Short: "View persisted job-attempt logs (retained for 30 days)"}
	show := &cobra.Command{
		Use: "show ATTEMPT-ID", Short: "Show a complete log using its attempt ID or an unambiguous prefix",
		Args:    cobra.ExactArgs(1),
		Example: "  nod log show 1a2b3c4d\n  nod log show 1a2b3c4d --format json",
		RunE: func(cmd *cobra.Command, args []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			interactive, err := cmd.Flags().GetBool("interactive")
			if err != nil {
				return app.failure(err, true)
			}
			if interactive && (effective.Settings.Format == "json" || effective.Settings.NonInteractive ||
				!ui.IsTerminal(app.options.Stdout) || !ui.IsTerminal(app.options.Stdin)) {
				return app.failure(fmt.Errorf("--interactive requires terminal input/output, text format, and interactive mode"), true)
			}
			page := effective.Settings.Format == "text" && !effective.Settings.NonInteractive &&
				ui.IsTerminal(app.options.Stdout) && ui.IsTerminal(app.options.Stdin)
			store, err := app.openLogStore(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			record, err := store.Lookup("logs", args[0], time.Now())
			if err != nil {
				invalid := errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrAmbiguous) || errors.Is(err, storage.ErrInvalidID)
				return app.failure(errors.Join(err, store.Close()), invalid)
			}
			app.outcome.Data = ui.LogContent{
				Record: record,
				Copy: func(output io.Writer) (err error) {
					defer func() { err = errors.Join(err, store.Close()) }()
					if interactive {
						return ui.ViewLog(cmd.Context(), app.options.Stdin, app.options.Stdout, func(writer io.Writer) error {
							return store.Read(record, writer)
						})
					}
					if page {
						return ui.Page(cmd.Context(), app.options.Stdin, app.options.Stdout, app.options.Stderr, func(writer io.Writer) error {
							return store.Read(record, writer)
						})
					}
					return store.Read(record, output)
				},
			}
			return nil
		},
	}
	show.Flags().Bool("interactive", false, "Browse the full log with scrolling (q or Esc closes)")
	command.AddCommand(show, &cobra.Command{
		Use: "prune", Short: "Remove expired records and unreferenced stored content",
		Long: "Prune expired records and unreferenced content from the private store. " +
			"Store access also prunes automatically; pruning is not limited to log records.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			store, err := app.openLogStore(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			if err := store.Close(); err != nil {
				return app.failure(err, false)
			}
			app.outcome.Data = map[string]int{"retention_days": 30}
			return nil
		},
	})
	return command
}
