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
	ocibackend "github.com/azinke/nodra/pkg/backend/oci"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/azinke/nodra/pkg/workspace"
	"github.com/spf13/cobra"
)

// keptWorkspaceRetention bounds how long failed workspaces kept for
// inspection survive before pruning.
const keptWorkspaceRetention = 7 * 24 * time.Hour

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
// configured workspace itself. Runs of loaded that may start containers are
// marked so that prune removes their containers first.
func workspaceProvider(s settings.Settings, loaded workflow.Workflow) (engine.WorkspaceProvider, error) {
	if s.Isolation == "shared" {
		return nil, nil
	}
	seed, err := workspace.ParseSeed(s.WorkspaceSeed)
	if err != nil {
		return nil, err
	}
	root := scratchRoot(s)
	return workspace.New(workspace.Options{
		Root: root, Source: s.Workspace, Seed: seed, KeepOnFailure: s.KeepFailedWorkspaces,
		DeferredSources: s.WorkspaceSeed != "empty",
		Exclude:         []string{root, s.StorageRoot}, Containers: s.Frontend == "gitlab" && workflowUsesContainers(loaded),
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
	command.AddCommand(&cobra.Command{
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
			result, err := app.pruneWorkspaces(cmd, effective.Settings)
			if err != nil {
				return app.failure(err, false)
			}
			app.outcome.Data = map[string]any{"removed_runs": result.Runs, "kept_workspaces": result.Kept}
			return nil
		},
	})
	return command
}

// pruneWorkspaces removes stale run workspaces. Containers and service networks
// of each run are removed first, so none can still write into a workspace being deleted.
func (app *application) pruneWorkspaces(cmd *cobra.Command, s settings.Settings) (workspace.PruneResult, error) {
	s.Frontend = "gitlab" // selects the OCI backend
	backend, err := app.executionBackend(s, nil)
	if err != nil {
		return workspace.PruneResult{}, err
	}
	containers, _ := backend.(*ocibackend.Backend)
	return workspace.Prune(cmd.Context(), scratchRoot(s), workspace.PruneOptions{
		Retention: keptWorkspaceRetention,
		BeforeRemove: func(ctx context.Context, run workspace.Run) error {
			if !run.Containers {
				return nil
			}
			if containers == nil {
				return errors.New("no container backend to remove the run's containers")
			}
			return containers.RemoveRunContainers(ctx, []string{run.ID})
		},
	})
}
