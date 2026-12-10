package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/azinke/nodra/internal/cli/logs"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/internal/termsafe"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/spf13/cobra"
)

type runSummary struct {
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
	Status  string    `json:"status"`
	Name    string    `json:"name"`
	Project string    `json:"project"`
}

func (app *application) runsCommand() *cobra.Command {
	var showAll bool
	command := &cobra.Command{
		Use: "runs", Short: "List retained runs, newest first", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			store, err := storelocal.Open(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			records, err := store.List("runs", time.Now())
			summaries := make([]runSummary, 0, len(records))
			scope := storeScope(effective.Settings)
			resolvedPaths := make(map[string]string)
			resolveProject := func(path string) string {
				if resolved, ok := resolvedPaths[path]; ok {
					return resolved
				}
				resolved, resolveErr := filepath.EvalSymlinks(path)
				if resolveErr != nil {
					// An unavailable path cannot establish an alias match.
					resolvedPaths[path] = ""
					return ""
				}
				resolvedPaths[path] = resolved
				return resolved
			}
			matchesWorkspace := func(runScope, project string) bool {
				if runScope == scope {
					return true
				}
				if runScope == "" || !filepath.IsAbs(project) {
					return false
				}
				current := resolveProject(effective.Settings.Workspace)
				return current != "" && resolveProject(project) == current
			}
			hidden := false
			if err == nil {
				for _, record := range records {
					metadataMatched := false
					if !showAll && len(record.Metadata) > 0 {
						var metadata logs.RunRecordMetadata
						if err = json.Unmarshal(record.Metadata, &metadata); err != nil {
							err = fmt.Errorf("decode stored run metadata %s: %w", record.ID, err)
							break
						}
						if metadata.Scope != "" {
							if !matchesWorkspace(metadata.Scope, metadata.Project) {
								hidden = true
								continue
							}
							metadataMatched = true
						}
					}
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
					var snapshot engine.RunSnapshot
					if readErr = json.Unmarshal(content.Bytes(), &snapshot); readErr != nil {
						err = fmt.Errorf("decode stored run %s: %w", record.ID, readErr)
						break
					}
					if snapshot.Version != 1 || snapshot.ID != record.ID ||
						snapshot.Result != nil && snapshot.Result.ID != record.ID {
						err = fmt.Errorf("invalid stored run version or ID: %s", record.ID)
						break
					}
					if !showAll && !metadataMatched && !matchesWorkspace(snapshot.Scope, snapshot.Project) {
						hidden = true
						continue
					}
					status := "incomplete"
					if snapshot.Result != nil {
						switch snapshot.Result.Outcome {
						case engine.OutcomeSuccess, engine.OutcomeFailed, engine.OutcomeCanceled, engine.OutcomeIncomplete:
						default:
							err = fmt.Errorf("invalid stored run outcome: %s", record.ID)
						}
						if err != nil {
							break
						}
						status = strings.ToLower(string(snapshot.Result.Outcome))
					}
					name := snapshot.Plan.Name
					if name == "" {
						name = snapshot.Workflow
					}
					summaries = append(summaries, runSummary{
						ID: record.ID, Created: record.Created, Status: status,
						Name: name, Project: snapshot.Project,
					})
				}
			}
			if err = errors.Join(err, store.Close()); err != nil {
				return app.failure(err, false)
			}
			if effective.Settings.Format != "text" {
				app.outcome.Data = summaries
				return nil
			}
			copySummaries := func(output io.Writer) error {
				table := tabwriter.NewWriter(output, 0, 0, 2, ' ', 0)
				if _, err := fmt.Fprintln(table, "RUN ID\tSTARTED\tSTATUS\tNAME\tPROJECT"); err != nil {
					return err
				}
				for _, summary := range summaries {
					name := summary.Name
					if name == "" {
						name = "-"
					} else {
						name = safeRunField(name)
					}
					if _, err := fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", summary.ID,
						summary.Created.UTC().Format(time.RFC3339), summary.Status, name, displayProject(summary.Project)); err != nil {
						return err
					}
				}
				if err := table.Flush(); err != nil {
					return err
				}
				if len(summaries) == 0 && hidden {
					_, err := fmt.Fprintln(output, "No runs for this workspace. Use --all to see other or older runs.")
					return err
				}
				return nil
			}
			page := !effective.Settings.NonInteractive && ui.IsTerminal(app.options.Stdin) && ui.IsTerminal(app.options.Stdout)
			app.outcome.Data = ui.LogContent{Copy: func(output io.Writer) error {
				if page {
					return ui.Page(cmd.Context(), app.options.Stdin, app.options.Stdout, app.options.Stderr, false, copySummaries)
				}
				return copySummaries(output)
			}}
			return nil
		},
	}
	command.AddCommand(app.runsDiffCommand(), app.runsTrendsCommand())
	command.Flags().BoolVar(&showAll, "all", false, "List runs from all projects")
	return command
}

func displayProject(project string) string {
	if project == "" {
		return "-"
	}
	project = safeRunField(project)
	if home, err := os.UserHomeDir(); err == nil {
		if project == home {
			project = "~"
		} else if strings.HasPrefix(project, home+string(filepath.Separator)) {
			project = "~" + project[len(home):]
		}
	}
	const maxProjectLength = 40
	runes := []rune(project)
	if len(runes) > maxProjectLength {
		project = "..." + string(runes[len(runes)-(maxProjectLength-3):])
	}
	return project
}

func safeRunField(value string) string {
	value = string(termsafe.Clean([]byte(value)))
	return strings.NewReplacer("\n", " ", "\t", " ").Replace(value)
}
