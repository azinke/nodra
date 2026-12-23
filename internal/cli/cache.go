package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/cache"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/transfer"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/spf13/cobra"
)

func (app *application) cacheCommand() *cobra.Command {
	command := &cobra.Command{Use: "cache", Short: "Extract and remove retained job caches"}
	var output string
	var force bool
	extract := &cobra.Command{
		Use: "extract KEY", Short: "Extract the current workspace's cache stored under a resolved key",
		Args:    cobra.ExactArgs(1),
		Example: "  nod cache extract default --output ./cache\n  nod cache extract deps-1a2b --output ./cache --force",
		RunE: func(cmd *cobra.Command, args []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			if output == "" {
				return app.failure(fmt.Errorf("cache extraction requires --output DIR"), true)
			}
			key := args[0]
			if !workflow.ValidCacheKey(key) {
				return app.failure(fmt.Errorf("invalid cache key %q", key), true)
			}
			destination := output
			if !filepath.IsAbs(destination) {
				destination = filepath.Join(app.options.Dir, destination)
			}
			destination, err = filepath.Abs(destination)
			if err != nil {
				return app.failure(err, false)
			}
			store, err := storelocal.Open(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			content, extractErr := func() (ui.CacheExtraction, error) {
				caches, err := storage.NewCacheWithLimit(store, effective.Settings.CacheMaxSize)
				if err != nil {
					return ui.CacheExtraction{}, err
				}
				scope := storeScope(effective.Settings)
				// Check for a hit first so a miss never creates the destination.
				if _, err := caches.Expiry(cmd.Context(), scope, key); err != nil {
					if errors.Is(err, storage.ErrNotFound) {
						return ui.CacheExtraction{}, fmt.Errorf("cache %q: %w", key, err)
					}
					return ui.CacheExtraction{}, err
				}
				if err := os.MkdirAll(destination, 0o755); err != nil {
					return ui.CacheExtraction{}, fmt.Errorf("create cache destination: %w", err)
				}
				files, err := cache.Extract(cmd.Context(), caches, scope, key, destination, force)
				if errors.Is(err, storage.ErrNotFound) {
					err = fmt.Errorf("cache %q: %w", key, err)
				}
				if err != nil {
					return ui.CacheExtraction{}, fmt.Errorf("%w%s", err, transfer.CacheLimitHint(err, caches.MaxBytes()))
				}
				return ui.CacheExtraction{Key: key, Output: destination, Files: files}, nil
			}()
			if err := errors.Join(extractErr, store.Close()); err != nil {
				invalid := errors.Is(extractErr, storage.ErrNotFound) || errors.Is(extractErr, fs.ErrExist)
				return app.failure(err, invalid)
			}
			app.outcome.Data = content
			return nil
		},
	}
	extract.Flags().StringVar(&output, "output", "", "Destination directory (required; relative to the invocation directory)")
	extract.Flags().BoolVar(&force, "force", false, "Replace existing files in the destination")
	remove := &cobra.Command{
		Use: "remove KEY", Short: "Remove a cache stored under a resolved key",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			key := args[0]
			if !workflow.ValidCacheKey(key) {
				return app.failure(fmt.Errorf("invalid cache key %q", key), true)
			}
			yes, _ := cmd.Flags().GetBool("yes")
			if !yes {
				if effective.Settings.NonInteractive || !ui.IsTerminalInput(app.options.Stdin) {
					return app.failure(fmt.Errorf("non-interactive cache remove requires --yes"), true)
				}
				confirmed, err := ui.Confirm(
					fmt.Sprintf("Remove cache %s for the current workspace? [y/N] ", key),
					app.options.Stdin, app.options.Stderr,
				)
				if err != nil {
					return app.failure(err, false)
				}
				if !confirmed {
					app.outcome.Data = ui.CacheRemoved{Key: key, Canceled: true}
					return nil
				}
			}
			store, err := storelocal.Open(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			caches, err := storage.NewCache(store)
			if err == nil {
				var removed bool
				removed, err = caches.Remove(cmd.Context(), storeScope(effective.Settings), key)
				if err == nil {
					app.outcome.Data = ui.CacheRemoved{Key: key, Removed: removed}
				}
			}
			err = errors.Join(err, store.Close())
			if err != nil {
				return app.failure(err, false)
			}
			return nil
		},
	}
	remove.Flags().Bool("yes", false, "Confirm removing the cache entry")
	command.AddCommand(extract, remove)
	return command
}
