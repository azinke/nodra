package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/cli/ui"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func planEnvironmentTimers(cmd *cobra.Command, timers map[string]environmentTimer) ([]string, []workflow.Diagnostic) {
	omitted, foregroundReap := environmentManualReplayOptions(cmd)
	var generations []string
	var diagnostics []workflow.Diagnostic
	for _, name := range slices.Sorted(maps.Keys(timers)) {
		timer := timers[name]
		if timer.linkedDeployment != "" && len(omitted) > 0 {
			command := "nod env stop NAME RUN-ID"
			if foregroundReap {
				command = "nod env reap"
			}
			diagnostics = append(diagnostics, workflow.Diagnostic{
				Severity: workflow.SeverityWarning,
				Code:     "cli.environment.timer.manual",
				Message: fmt.Sprintf("Automatic cleanup for environment %q from run %s needs manual replay because the worker omits %s. When cleanup is due, use %s with the original execution options.",
					name, timer.linkedDeployment, strings.Join(omitted, ", "), command),
			})
			continue
		}
		generations = append(generations, timer.generation)
	}
	return generations, diagnostics
}

func (app *application) startEnvironmentTimers(cmd *cobra.Command, s settings.Settings, generations []string) error {
	if app.options.UserConfig != "" || app.options.Frontends != nil || app.options.SecretStore != nil {
		return nil
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"env", "reap", "--wait", "--quiet", "--non-interactive"}
	args = append(args, environmentReplayFlags(cmd, s, false)...)
	for _, generation := range generations {
		args = append(args, "--generation="+generation)
	}
	worker := exec.Command(executable, args...)
	// The workspace is passed explicitly. Keep invocation-relative options,
	// including --config, relative to the original invocation.
	worker.Dir = app.options.Dir
	if err := detachProcess(worker); err != nil {
		return err
	}
	if err := worker.Start(); err != nil {
		return err
	}
	go func() { _ = worker.Wait() }()
	return nil
}

// Find options that can change the retained deployment fingerprint but cannot
// be replayed by a background worker. Only flag names go into diagnostics.
func environmentManualReplayOptions(cmd *cobra.Command) (omitted []string, foregroundReap bool) {
	foregroundReap = true
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		if !workflowFlagRequested(flag) || environmentReplayFlag(flag.Name, false) || flag.Value.String() == "" {
			return
		}
		if list, ok := flag.Value.(pflag.SliceValue); ok && len(list.GetSlice()) == 0 {
			return
		}
		if !environmentReplayFlag(flag.Name, true) {
			switch flag.Name {
			case "remote-project", "vars", "vars-from", "protected-ref", "publish":
				foregroundReap = false
			default:
				return
			}
		}
		omitted = append(omitted, "--"+flag.Name)
	})
	return omitted, foregroundReap
}

// Automatic workers keep only execution options safe to pass to a long-lived
// process. A foreground reap can take additional per-invocation overrides.
func environmentReplayFlag(name string, foreground bool) bool {
	switch name {
	case "config", skipCommandDefaultsFlag, "backend", "runners", "shell", "offline", "pages", "pages-url",
		"registry", "registry-image", "registry-user-env", "registry-password-env",
		"isolation", "workspace-seed", "keep-failed-workspaces", "concurrency", "grace-period", "commit", "staged", "require-clean", "submodule-host",
		"gitlab-url", "gitlab-max-source-files", "gitlab-max-extends-depth", "source-host", "project-workspace", "gitlab-token-env", "gitlab-template-ref", "ref", "mr", "event", "no-git-context",
		"secret-provider", "secret-env", "secret-grant", "child-secret-grant", "artifact-source", "artifact-url", "artifact-host",
		"artifact-token-env", "artifact-token-ref", "artifact-from":
		return true
	case "env", "input", "job-input", "security-opt", "changed-path", "compare-to-changes":
		return foreground
	default:
		return false
	}
}

func environmentReplayFlags(cmd *cobra.Command, s settings.Settings, foreground bool) []string {
	args := []string{"--workspace=" + s.Workspace, "--storage-root=" + s.StorageRoot}
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		if !environmentReplayFlag(flag.Name, foreground) {
			return
		}
		if list, ok := flag.Value.(pflag.SliceValue); ok {
			for _, value := range list.GetSlice() {
				args = append(args, "--"+flag.Name+"="+value)
			}
			return
		}
		args = append(args, "--"+flag.Name+"="+flag.Value.String())
	})
	return args
}

type environmentReapResult struct {
	Stopped []string `json:"stopped"`
}

func (result environmentReapResult) Write(output io.Writer) error {
	if len(result.Stopped) == 0 {
		_, err := fmt.Fprintln(output, "No due environments stopped")
		return err
	}
	for _, name := range result.Stopped {
		if _, err := fmt.Fprintf(output, "Stopped environment %q\n", name); err != nil {
			return err
		}
	}
	return nil
}

func (app *application) reapEnvironmentsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use: "reap", Short: "Stop environments whose local timers have expired", Args: cobra.NoArgs,
		Long:        "Stop due environments in the workspace. Each cleanup uses the workflow recorded by its deployment.",
		Annotations: map[string]string{"workflow-help": "true"},
		RunE:        app.reapEnvironments,
	}
	addWorkflowFlags(cmd, "reap")
	cmd.Flags().Bool("wait", false, "Wait for pending environment timers to expire")
	cmd.Flags().StringArray("generation", nil, "Monitor only these environment timer generations")
	_ = cmd.Flags().MarkHidden("generation")
	return cmd
}

func (app *application) reapEnvironments(cmd *cobra.Command, _ []string) (resultErr error) {
	effective, err := app.configure(cmd)
	if err != nil {
		return err
	}
	store, err := storelocal.Open(effective.Settings.StorageRoot)
	if err != nil {
		return app.failure(err, false)
	}
	defer func() { resultErr = errors.Join(resultErr, store.Close()) }()
	wait, _ := cmd.Flags().GetBool("wait")
	generations, _ := cmd.Flags().GetStringArray("generation")
	selected := make(map[string]bool, len(generations))
	for _, generation := range generations {
		if !workflow.ValidRunID(generation) {
			return app.failure(errors.New("invalid environment timer generation"), true)
		}
		selected[generation] = true
	}
	scope := storeScope(effective.Settings)
	args := environmentReplayFlags(cmd, effective.Settings, len(generations) == 0)
	result := environmentReapResult{Stopped: []string{}}
	failed := make(map[string]bool)
	var cleanupErrors error
	for {
		states, err := store.Environments(scope)
		if err != nil {
			return app.failure(err, false)
		}
		sort.Slice(states, func(i, j int) bool {
			if states[i].Deadline.Equal(states[j].Deadline) {
				return states[i].Name < states[j].Name
			}
			return states[i].Deadline.Before(states[j].Deadline)
		})
		var next time.Time
		for _, state := range states {
			if state.Deadline.IsZero() || state.CleanupRun != "" || failed[state.Generation] || len(selected) > 0 && !selected[state.Generation] {
				continue
			}
			if store.Now().Before(state.Deadline) {
				next = state.Deadline
				break
			}
			stopped, err := app.reapEnvironment(cmd.Context(), store, scope, effective.Settings.Workspace, state, args)
			if err != nil {
				failed[state.Generation] = true
				cleanupErrors = errors.Join(cleanupErrors, fmt.Errorf("environment %q: %w", state.Name, err))
			} else if stopped {
				result.Stopped = append(result.Stopped, state.Name)
			}
		}
		app.outcome.Data = ui.TextResult{Data: result, Write: result.Write}
		if !wait || next.IsZero() {
			break
		}
		// A new deployment can supersede the selected generations while waiting.
		timer := time.NewTimer(min(time.Until(next), 2*time.Second))
		select {
		case <-cmd.Context().Done():
			timer.Stop()
			return app.failure(cmd.Context().Err(), false)
		case <-timer.C:
		}
	}
	if cleanupErrors != nil {
		return app.failure(cleanupErrors, false)
	}
	return nil
}

func (app *application) reapEnvironment(ctx context.Context, store *storelocal.Store, scope, workspace string, due storelocal.EnvironmentState, args []string) (bool, error) {
	if !due.HasStop {
		return expireEnvironment(ctx, store, scope, due)
	}
	source, err := readRunSnapshot(store, due.DeploymentRun)
	if err != nil {
		return false, fmt.Errorf("read retained deployment: %w", err)
	}
	if source.Scope != scope || source.Project != workspace || source.Result == nil || !filepath.IsAbs(source.WorkflowIdentity) {
		return false, errors.New("timer requires a completed deployment from this workspace")
	}
	arguments := []string{"env", "stop", "--timer-generation=" + due.Generation, "--format=json", "--non-interactive", "--quiet"}
	for _, arg := range args {
		name, _, _ := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		if source.Frontend != "json" || !slices.Contains(gitLabOnlyWorkflowFlags, name) {
			arguments = append(arguments, arg)
		}
	}
	// A prepare/access job can renew a deployment from a different workflow.
	// Resolve that workflow and let the stop command verify its fingerprint.
	arguments = append(arguments, "--file="+source.WorkflowIdentity, "--frontend="+source.Frontend)
	arguments = append(arguments, "--", due.Name, due.DeploymentRun)
	options := app.options
	var diagnostic startupLog
	options.Stdin, options.Stdout, options.Stderr = nil, &diagnostic, io.Discard
	switch code := Execute(ctx, arguments, options); code {
	case 0:
		return true, nil
	case 130:
		return false, context.Canceled
	default:
		var details struct{ Error string }
		if json.Unmarshal(diagnostic.buffer.Bytes(), &details) == nil {
			if details.Error == errEnvironmentTimerStale.Error() {
				return false, nil
			}
			if details.Error != "" {
				return false, errors.New(details.Error)
			}
		}
		return false, fmt.Errorf("cleanup exited with status %d (deployment run %s)", code, due.DeploymentRun)
	}
}

func expireEnvironment(ctx context.Context, store *storelocal.Store, scope string, due storelocal.EnvironmentState) (stopped bool, resultErr error) {
	lease, err := store.LockEnvironment(ctx, scope, due.Name)
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, lease.Close()) }()
	state, err := lease.State()
	if err != nil || state.Generation != due.Generation || state.HasStop || state.CleanupRun != "" ||
		state.Deadline.IsZero() || store.Now().Before(state.Deadline) {
		return false, err
	}
	return true, lease.Remove()
}
