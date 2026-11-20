package cli

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/spf13/cobra"
)

func (app *application) storageCommand() *cobra.Command {
	command := &cobra.Command{Use: "storage", Short: "Inspect and prune persisted storage"}
	stats := &cobra.Command{
		Use: "stats", Short: "Show persisted storage usage and retention",
		Long: "Reports records, retention, and stored byte counts without pruning. Opening the store may initialize its directories or migrate a legacy blob layout.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			store, err := storelocal.Open(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			stats, statsErr := store.Stats(store.Now())
			statsErr = errors.Join(statsErr, store.Close())
			if statsErr != nil {
				return app.failure(statsErr, false)
			}
			kinds := make([]ui.StorageKindStats, 0, len(stats.Kinds))
			for name, value := range stats.Kinds {
				kinds = append(kinds, ui.StorageKindStats{
					Kind: name, Records: value.Records, ExpiredRecords: value.ExpiredRecords,
					MissingBlobRecords: value.MissingBlobRecords,
					OldestCreated:      optionalTime(value.OldestCreated), NewestCreated: optionalTime(value.NewestCreated),
					NextExpiry: optionalTime(value.NextExpiry), LogicalBlobBytes: value.LogicalBlobBytes,
					UniqueBlobBytes: value.UniqueBlobBytes, RecordBytes: value.RecordBytes,
				})
			}
			sort.Slice(kinds, func(i, j int) bool { return kinds[i].Kind < kinds[j].Kind })
			app.outcome.Data = ui.StorageStats{
				GeneratedAt: stats.GeneratedAt, Kinds: kinds, UniqueBlobBytes: stats.UniqueBlobBytes,
				OrphanBlobs: stats.OrphanBlobs, OrphanBlobBytes: stats.OrphanBlobBytes,
				MissingBlobRecords: stats.MissingBlobRecords,
				RecordBytes:        stats.RecordBytes, TemporaryFiles: stats.TemporaryFiles,
				TemporaryBytes: stats.TemporaryBytes, TotalBytes: stats.TotalBytes,
			}
			return nil
		},
	}
	command.AddCommand(stats, app.storagePruneCommand("prune", nil))
	return command
}

func optionalTime(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	return &value
}

func (app *application) storagePruneCommand(name string, defaultKinds []string) *cobra.Command {
	var kinds []string
	var olderThan string
	var dryRun bool
	var yes bool
	long := "Expired records are always removed across all kinds. Use --older-than to also remove live records by age; --kind limits that age-based removal only. Dry-run skips pruning, though opening the store may initialize its directories or migrate a legacy blob layout."
	if len(defaultKinds) > 0 {
		long = "Expired records are always removed across all kinds. Use --older-than to also remove live records in this command's fixed kind. Dry-run skips pruning, though opening the store may initialize its directories or migrate a legacy blob layout."
	}
	command := &cobra.Command{
		Use: name, Short: "Remove expired storage and optionally older records",
		Long: long,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			selectedKinds := kinds
			if len(defaultKinds) > 0 {
				selectedKinds = defaultKinds
			}
			for _, kind := range selectedKinds {
				switch kind {
				case "log", "run", "artifact", "cache", "pages":
				default:
					return app.failure(fmt.Errorf("unknown storage kind %q (choose log, run, artifact, cache, or pages)", kind), true)
				}
			}
			age, err := parseOlderThan(olderThan)
			if err != nil {
				return app.failure(err, true)
			}
			before := time.Time{}
			if age > 0 {
				before = time.Now().Add(-age)
			}
			options := storage.PruneOptions{Before: before, Kinds: selectedKinds, DryRun: dryRun}
			store, err := storelocal.Open(effective.Settings.StorageRoot)
			if err != nil {
				return app.failure(err, false)
			}
			var release func() error
			plan, planErr := store.PruneSelected(store.Now(), storage.PruneOptions{
				Before: before, Kinds: selectedKinds, DryRun: true,
			})
			if planErr != nil {
				return app.failure(errors.Join(planErr, closeMaintenance(store, release)), false)
			}
			if age > 0 && !dryRun && plan.OlderRecords > 0 && !yes {
				nonInteractive := effective.Settings.NonInteractive || !ui.IsTerminalInput(app.options.Stdin)
				if nonInteractive {
					return app.failure(errors.Join(
						fmt.Errorf("--older-than requires --yes in non-interactive mode"),
						closeMaintenance(store, release),
					), true)
				}
				confirmed, confirmErr := ui.Confirm(
					fmt.Sprintf("Remove live records older than %s? [y/N] ", olderThan),
					app.options.Stdin, app.options.Stderr,
				)
				if confirmErr != nil {
					return app.failure(errors.Join(confirmErr, closeMaintenance(store, release)), false)
				}
				if !confirmed {
					closeErr := closeMaintenance(store, release)
					if closeErr != nil {
						return app.failure(closeErr, false)
					}
					app.outcome.Data = ui.StoragePrune{Canceled: true}
					return nil
				}
			}
			if age > 0 && !dryRun && plan.OlderRecords > 0 {
				release, err = store.AcquireMaintenanceLease()
				if err != nil {
					return app.failure(errors.Join(err, store.Close()), false)
				}
				plan, planErr = store.PruneSelected(store.Now(), storage.PruneOptions{
					Before: before, Kinds: selectedKinds, DryRun: true,
				})
				if planErr != nil {
					return app.failure(errors.Join(planErr, closeMaintenance(store, release)), false)
				}
			}
			result := plan
			if !dryRun {
				result, err = store.PruneSelected(store.Now(), options)
			}
			if err != nil {
				return app.failure(errors.Join(err, closeMaintenance(store, release)), false)
			}
			if err := closeMaintenance(store, release); err != nil {
				return app.failure(err, false)
			}
			app.outcome.Data = ui.StoragePrune{
				DryRun: result.DryRun, ExpiredRecords: result.ExpiredRecords,
				OlderRecords: result.OlderRecords, RecordsByKind: result.RecordsByKind,
				EstimatedReclaimableBytes: result.EstimatedReclaimableBytes,
				TemporaryFiles:            result.TemporaryFiles, TemporaryBytes: result.TemporaryBytes,
				ReclaimedBlobBytes: result.ReclaimedBlobBytes, ReclaimedBlobs: result.ReclaimedBlobs,
				RemovedTemporaryFiles: result.RemovedTemporaryFiles,
			}
			return nil
		},
	}
	if len(defaultKinds) == 0 {
		command.Flags().StringArrayVar(&kinds, "kind", nil, "Limit --older-than removal to log, run, artifact, cache, or pages (repeatable)")
	}
	command.Flags().StringVar(&olderThan, "older-than", "", "Also remove live records older than a duration (e.g. 4w, 30d, 72h)")
	command.Flags().BoolVar(&dryRun, "dry-run", false, "Report candidates without pruning records or content")
	command.Flags().BoolVar(&yes, "yes", false, "Confirm removal of live records older than --older-than")
	return command
}

func closeMaintenance(store *storelocal.Store, release func() error) error {
	if release != nil {
		return errors.Join(release(), store.Close())
	}
	return store.Close()
}

func parseOlderThan(value string) (time.Duration, error) {
	if value == "" {
		return 0, nil
	}
	for suffix, multiplier := range map[string]time.Duration{"d": 24 * time.Hour, "w": 7 * 24 * time.Hour} {
		if strings.HasSuffix(value, suffix) {
			count, err := strconv.ParseInt(strings.TrimSuffix(value, suffix), 10, 64)
			if err != nil || count <= 0 || count > math.MaxInt64/int64(multiplier) {
				return 0, fmt.Errorf("invalid --older-than duration %q", value)
			}
			return time.Duration(count) * multiplier, nil
		}
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("invalid --older-than duration %q", value)
	}
	return duration, nil
}
