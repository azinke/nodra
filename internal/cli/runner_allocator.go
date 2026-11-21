package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/runnerpool"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/spf13/cobra"
)

type runnerAllocator struct {
	pools  *runnerpool.Allocator
	config *runnerConfig
}

type runnerSummary struct {
	Name        string   `json:"name"`
	Backend     string   `json:"backend,omitempty"`
	Executor    string   `json:"executor,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	RunUntagged bool     `json:"run_untagged"`
	Concurrency int      `json:"concurrency"`
	Pool        string   `json:"pool,omitempty"`
}

func (allocator *runnerAllocator) TryAcquire(ctx context.Context, name string, identity engine.JobIdentity) (engine.RunnerLease, bool, error) {
	profile, ok := allocator.config.Runners[name]
	if !ok {
		return nil, false, fmt.Errorf("runner %q is no longer configured", name)
	}
	if profile.Pool == "" {
		return nil, true, nil
	}
	pool := allocator.config.Pools[profile.Pool]
	exclusive := make([]string, 0, len(profile.Resources.Exclusive))
	seen := make(map[string]bool)
	reserve := func(key string) {
		if !seen[key] {
			seen[key] = true
			exclusive = append(exclusive, key)
		}
	}
	for _, resource := range profile.Resources.Exclusive {
		reserve("named:" + resource)
	}
	if profile.OCI != nil {
		for _, device := range profile.OCI.Devices {
			if err := device.verify(); err != nil {
				return nil, false, fmt.Errorf("verify device %q for runner %q: %w", device.Source, name, err)
			}
			reserve("device:" + filepath.Clean(device.resolved))
			key, err := hardwareDeviceKey(device.info)
			if err != nil {
				return nil, false, fmt.Errorf("identify device %q for runner %q: %w", device.Source, name, err)
			}
			if key != "" {
				reserve(key)
			}
		}
	}
	lease, available, err := allocator.pools.TryAcquire(ctx, runnerpool.Request{
		Runner: name, Concurrency: profile.Concurrency, Pool: profile.Pool,
		Capacity: runnerpool.Budget{CPU: int64(pool.Capacity.CPU), Memory: int64(pool.Capacity.Memory)},
		Reservation: runnerpool.Budget{
			CPU: int64(profile.Resources.CPU), Memory: int64(profile.Resources.Memory),
		},
		Exclusive: exclusive, RunID: identity.RunID, JobID: identity.JobID, Attempt: identity.Attempt,
	})
	if err != nil {
		return nil, false, err
	}
	if !available {
		return nil, false, nil
	}
	return lease, true, nil
}

func (app *application) runnerStateRoot() (string, error) {
	return settings.RunnerStateRoot(app.options.LookupEnv)
}

func (app *application) runnerPool() (*runnerpool.Allocator, error) {
	root, err := app.runnerStateRoot()
	if err != nil {
		return nil, err
	}
	return runnerpool.New(root)
}

func (app *application) resourceAllocator(config *runnerConfig) (engine.RunnerAllocator, error) {
	if config == nil {
		return nil, nil
	}
	for _, profile := range config.Runners {
		if profile.Pool != "" {
			pools, err := app.runnerPool()
			if err != nil {
				return nil, err
			}
			return &runnerAllocator{pools: pools, config: config}, nil
		}
	}
	return nil, nil
}

func (app *application) runnersCommand() *cobra.Command {
	command := &cobra.Command{Use: "runners", Short: "List runner profiles or inspect and recover shared allocations"}
	listCommand := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "List configured runner profiles", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			file, err := app.runnerFile(cmd)
			if err != nil {
				return app.failure(err, true)
			}
			config, err := loadRunners(effective.Settings.Workspace, file)
			if err != nil {
				return app.failure(err, true)
			}
			summaries := make([]runnerSummary, 0)
			if config != nil {
				for name, profile := range config.Runners {
					summaries = append(summaries, runnerSummary{
						Name: name, Backend: profile.Backend, Executor: profile.Executor,
						Tags: profile.Tags, RunUntagged: profile.RunUntagged,
						Concurrency: profile.Concurrency, Pool: profile.Pool,
					})
				}
			}
			sort.Slice(summaries, func(i, j int) bool { return summaries[i].Name < summaries[j].Name })
			app.outcome.Data = map[string]any{"runners": summaries}
			return nil
		},
	}
	listCommand.Flags().String("runners", "", "Explicit trusted runner profile YAML file")
	command.AddCommand(listCommand)
	command.AddCommand(&cobra.Command{
		Use: "leases", Short: "List active and retained runner allocations", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := app.configure(cmd); err != nil {
				return err
			}
			pool, err := app.runnerPool()
			if err != nil {
				return app.failure(err, false)
			}
			records, err := pool.List(cmd.Context())
			if err != nil {
				return app.failure(err, false)
			}
			app.outcome.Data = map[string]any{"leases": records}
			return nil
		},
	})
	recoverCommand := &cobra.Command{
		Use: "recover LEASE-ID", Short: "Release a retained allocation after confirming its jobs stopped",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := app.configure(cmd); err != nil {
				return err
			}
			confirmed, err := cmd.Flags().GetBool("confirm-stopped")
			if err != nil {
				return app.failure(err, true)
			}
			if !confirmed {
				return app.failure(errors.New("verify that the job, containers and processes have stopped, then pass --confirm-stopped"), true)
			}
			pool, err := app.runnerPool()
			if err != nil {
				return app.failure(err, false)
			}
			if err := pool.Recover(cmd.Context(), args[0]); err != nil {
				return app.failure(err, false)
			}
			app.outcome.Data = map[string]any{"recovered": args[0]}
			return nil
		},
	}
	recoverCommand.Flags().Bool("confirm-stopped", false, "Confirm that the job, containers and processes have stopped")
	command.AddCommand(recoverCommand)
	return command
}
