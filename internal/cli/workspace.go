package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/backend/local"
	ocibackend "github.com/azinke/nodra/pkg/backend/oci"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/azinke/nodra/pkg/workspace"
	"github.com/spf13/cobra"
)

// keptWorkspaceRetention bounds how long failed workspaces kept for
// inspection survive before pruning.
const keptWorkspaceRetention = 7 * 24 * time.Hour

// interruptedPruneTimeout bounds the cleanup of interrupted runs during a new
// run. It exceeds the ten seconds runtimes allow a container to stop.
const interruptedPruneTimeout = 15 * time.Second

func scratchRoot(s settings.Settings) string {
	if s.ScratchRoot != "" {
		return s.ScratchRoot
	}
	return filepath.Join(s.StorageRoot, "workspaces")
}

// storeScope separates artifacts and caches of different projects.
func storeScope(s settings.Settings) string {
	digest := sha256.Sum256([]byte(s.Workspace))
	return "workspace:" + hex.EncodeToString(digest[:])
}

// workspaceProvider returns nil in shared mode, where every job runs in the
// configured workspace itself. Known container jobs are marked up front;
// deferred children record and sync their runtime before starting containers.
func workspaceProvider(s settings.Settings, loaded workflow.Workflow, hasOCI bool, poolRoot string, containerGitSeed bool) (engine.WorkspaceProvider, error) {
	if s.Isolation == "shared" {
		return nil, nil
	}
	seed, err := workspace.ParseSeed(s.WorkspaceSeed)
	if err != nil {
		return nil, err
	}
	root := scratchRoot(s)
	excluded := []string{root, s.StorageRoot}
	if poolRoot != "" {
		excluded = append(excluded, poolRoot)
	}
	return workspace.New(workspace.Options{
		Root: root, Source: s.Workspace, Seed: seed, KeepOnFailure: s.KeepFailedWorkspaces,
		DeferredSources:  s.WorkspaceSeed != "empty",
		ContainerGitSeed: containerGitSeed,
		Exclude:          excluded, Containers: hasOCI || s.Frontend == "gitlab" && workflowUsesContainers(loaded),
	})
}

func workflowUsesContainers(loaded workflow.Workflow) bool {
	visited := make(map[*workflow.Workflow]bool)
	var uses func(workflow.Workflow) bool
	uses = func(model workflow.Workflow) bool {
		for _, job := range model.Jobs() {
			if job.Action.Image != "" {
				return true
			}
			for _, step := range job.Steps {
				if step.Command.Image != "" {
					return true
				}
			}
			if job.Hooks != nil {
				for _, command := range job.Hooks.PreGetSources {
					if command.Image != "" {
						return true
					}
				}
				for _, commands := range [][]workflow.Command{job.Hooks.PostGetSources, job.Hooks.PreBuild, job.Hooks.PostBuild} {
					for _, command := range commands {
						if command.Image != "" {
							return true
						}
					}
				}
			}
			if job.Trigger != nil && job.Trigger.Workflow != nil && !visited[job.Trigger.Workflow] {
				visited[job.Trigger.Workflow] = true
				if uses(*job.Trigger.Workflow) {
					return true
				}
			}
		}
		return false
	}
	return uses(loaded)
}

// sharedWorkspaceWarning flags concurrent jobs racing in one directory.
func sharedWorkspaceWarning(s settings.Settings) (workflow.Diagnostic, bool) {
	if s.Isolation != "shared" || s.Concurrency == 1 {
		return workflow.Diagnostic{}, false
	}
	return workflow.Diagnostic{
		Severity: workflow.SeverityWarning, Code: "cli.isolation.shared",
		Message: "concurrent jobs share one workspace and may interfere; use --isolation isolated or --concurrency 1",
	}, true
}

func (app *application) workspaceCommand() *cobra.Command {
	command := &cobra.Command{Use: "workspace", Short: "Manage isolated job workspaces"}
	prune := &cobra.Command{
		Use:   "prune",
		Short: "Remove workspaces and container resources of finished or abandoned runs",
		Long: fmt.Sprintf("Removes job workspaces and container resources left by interrupted runs, and failed workspaces kept for inspection after %s. "+
			"Workspaces of running invocations are never removed.", keptWorkspaceRetention),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			confirmed, err := cmd.Flags().GetBool("confirm-stopped")
			if err != nil {
				return err
			}
			result, err := app.pruneWorkspaces(cmd.Context(), effective.Settings, confirmed, false)
			if err != nil {
				return app.failure(err, false)
			}
			app.outcome.Data = ui.WorkspacePrune{RemovedRuns: result.Runs, KeptWorkspaces: result.Kept}
			return nil
		},
	}
	prune.Flags().Bool("confirm-stopped", false, "Confirm containers and networks with an unknown runtime context are removed")
	command.AddCommand(prune)
	return command
}

// pruneInterruptedRuns removes leftovers of interrupted runs while a new run
// executes. The returned function waits for the cleanup within its time limit
// and reports a warning when anything could not be removed.
func (app *application) pruneInterruptedRuns(ctx context.Context, s settings.Settings) func() (workflow.Diagnostic, bool) {
	pruneCtx, cancel := context.WithTimeout(ctx, interruptedPruneTimeout)
	done := make(chan error, 1)
	go func() {
		_, err := app.pruneWorkspaces(pruneCtx, s, false, true)
		done <- err
	}()
	return func() (workflow.Diagnostic, bool) {
		defer cancel()
		var err error
		select {
		case err = <-done:
		case <-pruneCtx.Done():
			// The run may outlast the limit long after the cleanup finished.
			select {
			case err = <-done:
			default:
				err = pruneCtx.Err()
			}
		}
		if err == nil || ctx.Err() != nil {
			return workflow.Diagnostic{}, false
		}
		return workflow.Diagnostic{
			Severity: workflow.SeverityWarning, Code: "cli.workspace.prune",
			Message: "leftovers of interrupted runs could not be removed; run nod workspace prune for details",
		}, true
	}
}

// pruneWorkspaces removes stale run workspaces. Containers and service networks
// of each run are removed first, so none can still write into a workspace being deleted.
// With interruptedOnly, workspaces kept for inspection are left alone.
func (app *application) pruneWorkspaces(ctx context.Context, s settings.Settings, confirmed, interruptedOnly bool) (workspace.PruneResult, error) {
	s.Frontend = "gitlab" // selects the OCI backend
	backend, err := app.executionBackend(s, nil)
	if err != nil {
		return workspace.PruneResult{}, err
	}
	containers, _ := backend.(*ocibackend.Backend)
	return workspace.Prune(ctx, scratchRoot(s), workspace.PruneOptions{
		Retention: keptWorkspaceRetention, InterruptedOnly: interruptedOnly,
		BeforeRemove: func(ctx context.Context, run workspace.Run) error {
			if !run.Containers {
				return nil
			}
			if len(run.Runtimes) > 0 {
				baseEnv := app.executionEnvironment(s, nil)
				localBackend, err := local.New(local.Options{Workspace: s.Workspace, Environment: baseEnv})
				if err != nil {
					return err
				}
				for _, runtime := range run.Runtimes {
					if runtime.ContextUnknown {
						if !confirmed {
							return fmt.Errorf("container runtime %s used an unrecoverable client context; verify its containers and service networks are removed and rerun with --confirm-stopped", runtime.Path)
						}
						continue
					}
					configured, err := ocibackend.New(localBackend, ocibackend.Options{
						Workspace: s.Workspace, Environment: baseEnv, Runtime: runtime.Path,
						RuntimeEnvironment: runtime.Environment,
					})
					if err != nil {
						return fmt.Errorf("configure recorded container runtime %s: %w", runtime.Path, err)
					}
					if err := configured.RemoveRunContainers(ctx, []string{run.ID}); err != nil {
						return fmt.Errorf("clean recorded container runtime %s: %w", runtime.Path, err)
					}
				}
				return nil
			}
			if containers == nil {
				return errors.New("no container backend to remove the run's containers")
			}
			return containers.RemoveRunContainers(ctx, []string{run.ID})
		},
	})
}
