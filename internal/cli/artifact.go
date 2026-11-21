package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/spf13/cobra"
)

func (app *application) artifactCommand() *cobra.Command {
	command := &cobra.Command{Use: "artifact", Short: "List, extract and prune persisted job-attempt artifacts"}
	list := &cobra.Command{
		Use: "list", Short: "List retained artifacts for the workspace", Args: cobra.NoArgs,
		Aliases: []string{"ls"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			store, err := app.openLogStore(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			artifacts, listErr := listArtifacts(cmd.Context(), store, storeScope(effective.Settings), store.Now())
			if err := errors.Join(listErr, store.Close()); err != nil {
				return app.failure(err, false)
			}
			app.outcome.Data = ui.ArtifactList{Artifacts: artifacts}
			return nil
		},
	}
	var output string
	var force bool
	extract := &cobra.Command{
		Use: "extract ATTEMPT-ID", Short: "Extract artifacts using an attempt ID or an unambiguous prefix",
		Args:    cobra.ExactArgs(1),
		Example: "  nod artifact extract 1a2b3c4d --output ./artifacts\n  nod artifact extract 1a2b3c4d --output ./artifacts --force",
		RunE: func(cmd *cobra.Command, args []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			if output == "" {
				return app.failure(fmt.Errorf("artifact extraction requires --output DIR"), true)
			}
			destination := output
			if !filepath.IsAbs(destination) {
				destination = filepath.Join(app.options.Dir, destination)
			}
			destination, err = filepath.Abs(destination)
			if err != nil {
				return app.failure(err, false)
			}
			store, err := app.openLogStore(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			content, extractErr := func() (ui.ArtifactExtraction, error) {
				metadata, err := readJobMetadata(store, args[0])
				if err != nil {
					return ui.ArtifactExtraction{}, err
				}
				if metadata.ArtifactScope == "" {
					return ui.ArtifactExtraction{}, errors.New("stored attempt is missing its artifact scope")
				}
				stored, err := artifact.Load(cmd.Context(), store, metadata.ArtifactScope, artifact.Identity{
					RunID: metadata.RunID, JobID: metadata.Job, Attempt: metadata.Attempt,
				})
				if err != nil {
					return ui.ArtifactExtraction{}, fmt.Errorf("load job artifacts: %w", err)
				}
				if err := os.MkdirAll(destination, 0o755); err != nil {
					return ui.ArtifactExtraction{}, fmt.Errorf("create artifact destination: %w", err)
				}
				if err := artifact.Extract(cmd.Context(), stored, destination, force); err != nil {
					return ui.ArtifactExtraction{}, err
				}
				id := (engine.JobIdentity{RunID: metadata.RunID, JobID: metadata.Job, Attempt: metadata.Attempt}).AttemptID()
				return ui.ArtifactExtraction{ID: id, Output: destination, Files: stored.Paths()}, nil
			}()
			if err := errors.Join(extractErr, store.Close()); err != nil {
				invalid := errors.Is(extractErr, storage.ErrNotFound) ||
					errors.Is(extractErr, storage.ErrAmbiguous) || errors.Is(extractErr, storage.ErrInvalidID) ||
					errors.Is(extractErr, fs.ErrExist)
				return app.failure(err, invalid)
			}
			app.outcome.Data = content
			return nil
		},
	}
	extract.Flags().StringVar(&output, "output", "", "Destination directory (required; relative to the invocation directory)")
	extract.Flags().BoolVar(&force, "force", false, "Replace existing files in the destination")
	command.AddCommand(list, extract, app.storagePruneCommand("prune", []string{"artifact"}))
	return command
}

func listArtifacts(ctx context.Context, store *storelocal.Store, scope string, now time.Time) ([]ui.ArtifactSummary, error) {
	records, err := store.List("logs", now)
	if err != nil {
		return nil, fmt.Errorf("list retained job attempts: %w", err)
	}
	artifacts := make([]ui.ArtifactSummary, 0)
	for _, record := range records {
		metadata, err := readJobMetadata(store, record.ID)
		if err != nil {
			return nil, fmt.Errorf("read retained job attempt %s: %w", record.ID, err)
		}
		if metadata.ArtifactScope != scope {
			continue
		}
		stored, err := artifact.Load(ctx, store, metadata.ArtifactScope, artifact.Identity{
			RunID: metadata.RunID, JobID: metadata.Job, Attempt: metadata.Attempt,
		})
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("load job artifacts for attempt %s: %w", record.ID, err)
		}
		var bytes int64
		paths := stored.Paths()
		for _, path := range paths {
			size, ok := stored.Size(path)
			if !ok {
				return nil, fmt.Errorf("artifact %q for attempt %s is missing its size", path, record.ID)
			}
			bytes += size
		}
		artifacts = append(artifacts, ui.ArtifactSummary{
			Attempt: metadata.Attempt, Bytes: bytes, Files: len(paths), ID: record.ID,
			Job: metadata.Job, RunID: metadata.RunID,
		})
	}
	return artifacts, nil
}
