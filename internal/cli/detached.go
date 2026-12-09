package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/spf13/cobra"
)

const detachedWorkerCommand = "_detached-run"

type startupLog struct{ buffer bytes.Buffer }

func (log *startupLog) Write(data []byte) (int, error) {
	const limit = 8192
	if remaining := limit - log.buffer.Len(); remaining > 0 {
		_, _ = log.buffer.Write(data[:min(len(data), remaining)])
	}
	return len(data), nil
}

func (app *application) startDetached(cmd *cobra.Command, settings settings.Settings) (resultErr error) {
	if app.options.UserConfig != "" || app.options.Frontends != nil || app.options.SecretStore != nil {
		return app.failure(errors.New("detached runs require the standalone CLI settings and adapters"), true)
	}
	for _, name := range []string{"watch", "shell-on-failure"} {
		if enabled, _ := cmd.Flags().GetBool(name); enabled {
			return app.failure(fmt.Errorf("--detach cannot be combined with --%s", name), true)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		return app.failure(err, false)
	}
	store, err := storelocal.Open(settings.StorageRoot)
	if err != nil {
		return app.failure(err, false)
	}
	defer func() { resultErr = errors.Join(resultErr, store.Close()) }()
	id, err := engine.NewRunID()
	if err != nil {
		return app.failure(err, false)
	}
	worker := exec.Command(executable, append([]string{detachedWorkerCommand, id}, app.options.arguments...)...)
	worker.Dir = app.options.Dir
	var startup startupLog
	worker.Stderr = &startup
	if err := detachProcess(worker); err != nil {
		return app.failure(err, true)
	}
	if err := worker.Start(); err != nil {
		return app.failure(fmt.Errorf("start detached worker: %w", err), false)
	}
	done := make(chan error, 1)
	go func() { done <- worker.Wait() }()

	// Wait for the ordinary run record to confirm the worker passed preflight.
	// A slow worker remains detached and can be located using its returned ID.
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	started := func() (bool, error) {
		return app.detachedRunStarted(store, id)
	}
	for {
		if ready, err := started(); ready || err != nil {
			if err != nil {
				return app.failure(fmt.Errorf("check detached run %s: %w", id, err), false)
			}
			app.outcome.Data = ui.DetachedRun{ID: id, Started: true}
			return nil
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			app.outcome.Data = ui.DetachedRun{ID: id}
			return nil
		case <-cmd.Context().Done():
			app.outcome.Data = ui.DetachedRun{ID: id}
			return app.failure(cmd.Context().Err(), false)
		case workerErr := <-done:
			if ready, err := started(); ready || err != nil {
				if err != nil {
					return app.failure(err, false)
				}
				app.outcome.Data = ui.DetachedRun{ID: id, Started: true}
				return nil
			}
			if details := strings.TrimSpace(startup.buffer.String()); details != "" {
				return app.failure(fmt.Errorf("detached run %s could not start: %s", id, details), workerExitedWithUsageError(workerErr))
			}
			return app.failure(fmt.Errorf("detached run %s exited before execution (%v)", id, workerErr), false)
		}
	}
}

func (app *application) detachedRunStarted(store storage.Store, id string) (bool, error) {
	snapshot, err := readRunSnapshot(store, id)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	app.outcome.Diagnostics = append(app.outcome.Diagnostics, runnerFallbackDiagnostics(snapshot.Plan)...)
	return true, nil
}

func workerExitedWithUsageError(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 2
}

func writeWorkerPreflightFailure(output io.Writer, outcome ui.Outcome) {
	if _, hasRun := outcome.Data.(engine.RunResult); hasRun || outcome.ExitCode == 0 {
		return
	}
	if outcome.Error != "" {
		_, _ = fmt.Fprintln(output, outcome.Error)
		return
	}
	for _, diagnostic := range outcome.Diagnostics {
		if diagnostic.Severity == workflow.SeverityError {
			_, _ = fmt.Fprintln(output, diagnostic.Message)
		}
	}
}

func (app *application) runControlCommands() []*cobra.Command {
	ps := &cobra.Command{
		Use: "ps [RUN-ID]", Short: "List active detached runs or show a run's live jobs", Args: cobra.MaximumNArgs(1),
		RunE: app.activeDetachedRuns,
	}
	cancel := &cobra.Command{
		Use: "cancel RUN-ID", Short: "Request cancellation of a detached run", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := app.openControlStore(cmd)
			if err != nil {
				return err
			}
			id, err := store.CancelRun(args[0])
			if err = errors.Join(err, store.Close()); err != nil {
				return app.failure(err, invalidRunControl(err))
			}
			app.outcome.Data = ui.CanceledRun{ID: id}
			return nil
		},
	}
	approve := &cobra.Command{
		Use: "approve RUN-ID JOB", Short: "Approve a manual job in a detached run", Args: cobra.ExactArgs(2),
		RunE: app.approveDetachedJob,
	}
	return []*cobra.Command{ps, cancel, approve}
}

func (app *application) activeDetachedRuns(cmd *cobra.Command, args []string) (resultErr error) {
	store, err := app.openControlStore(cmd)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, store.Close()) }()
	if len(args) == 0 {
		ids, err := store.ActiveRuns()
		if err != nil {
			return app.failure(err, false)
		}
		app.outcome.Data = ui.ActiveRuns{IDs: append([]string{}, ids...)}
		return nil
	}
	id, err := store.ActiveRun(args[0])
	if err != nil {
		return app.failure(err, invalidRunControl(err))
	}
	activities, err := store.RunJobActivities(id)
	if err != nil {
		return app.failure(err, invalidRunControl(err))
	}
	status := ui.ActiveRunStatus{ID: id, Jobs: make([]ui.ActiveRunJob, 0, len(activities))}
	for _, activity := range activities {
		status.Jobs = append(status.Jobs, ui.ActiveRunJob(activity))
	}
	app.outcome.Data = status
	return nil
}

func invalidRunControl(err error) bool {
	return errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrAmbiguous) || errors.Is(err, storage.ErrInvalidID)
}

func (app *application) approveDetachedJob(cmd *cobra.Command, args []string) (resultErr error) {
	store, err := app.openControlStore(cmd)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, store.Close()) }()
	id, err := store.ActiveRun(args[0])
	if err != nil {
		return app.failure(err, invalidRunControl(err))
	}
	snapshot, err := readRunSnapshot(store, id)
	if err != nil {
		return app.failure(err, invalidRunControl(err))
	}
	for _, job := range liveManualJobs(snapshot.Plan) {
		if job != args[1] {
			continue
		}
		confirmed, err := store.ApprovalConfirmed(id, job)
		if err != nil {
			return app.failure(err, false)
		}
		if confirmed {
			app.outcome.Data = ui.ApprovedRunJob{ID: id, Job: job}
			return nil
		}
		activities, err := store.RunJobActivities(id)
		if err != nil {
			return app.failure(err, false)
		}
		for _, activity := range activities {
			if activity.RunID == id && activity.JobID == job && (activity.State == "optional" || activity.State == "running") {
				return app.failure(fmt.Errorf("manual job %q has left the approval queue in run %s", job, id), true)
			}
		}
		if err := store.ApproveRun(id, job); err != nil {
			return app.failure(err, invalidRunControl(err))
		}
		if err := waitDetachedApproval(cmd.Context(), store, id, job); err != nil {
			return app.failure(err, invalidRunControl(err))
		}
		app.outcome.Data = ui.ApprovedRunJob{ID: id, Job: job}
		return nil
	}
	return app.failure(fmt.Errorf("no manual job %q in active run %s", args[1], id), true)
}

func waitDetachedApproval(ctx context.Context, store *storelocal.Store, id, job string) error {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		confirmed, err := store.ApprovalConfirmed(id, job)
		if err != nil || confirmed {
			return err
		}
		if _, err := store.ActiveRun(id); err != nil {
			if !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			snapshot, err := readRunSnapshot(store, id)
			if err != nil {
				return err
			}
			if snapshot.Result != nil && slices.Contains(snapshot.Result.LiveApprovals, job) {
				return nil
			}
			return fmt.Errorf("run %s ended before accepting approval for job %q", id, job)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("active run %s did not accept approval for job %q", id, job)
		case <-ticker.C:
		}
	}
}

func liveManualJobs(plan engine.PlanSnapshot) []string {
	linkedStops := make(map[string]bool)
	for _, job := range plan.Jobs {
		if job.Environment != nil && job.Environment.OnStop != "" {
			linkedStops[job.Environment.OnStop] = true
		}
	}
	var jobs []string
	for _, job := range plan.Jobs {
		if job.Manual && job.BlockedReason == "" && !job.LinkedEnvironmentStop && !linkedStops[job.ID] {
			jobs = append(jobs, job.ID)
		}
	}
	return jobs
}

func (app *application) openControlStore(cmd *cobra.Command) (*storelocal.Store, error) {
	effective, err := app.configure(cmd)
	if err != nil {
		return nil, err
	}
	store, err := storelocal.Open(effective.Settings.StorageRoot)
	if err != nil {
		return nil, app.failure(err, false)
	}
	return store, nil
}

type detachedControl struct {
	handle    *storelocal.RunControl
	approvals <-chan string
	close     func() error
}

func (control detachedControl) Close() error {
	if control.close == nil {
		return nil
	}
	return control.close()
}

type detachedEventSink struct {
	engine.EventSink
	control *storelocal.RunControl
}

func (sink detachedEventSink) Emit(ctx context.Context, event engine.Event) error {
	if err := sink.EventSink.Emit(ctx, event); err != nil {
		return err
	}
	activity := storelocal.RunJobActivity{RunID: event.RunID, JobID: event.JobID}
	switch event.Type {
	case engine.EventJobApproved:
		return sink.control.ConfirmApproval(event.JobID)
	case engine.EventJobWaiting:
		activity.State = "manual"
	case engine.EventJobStarted:
		activity.State = "running"
		activity.AttemptID = (engine.JobIdentity{RunID: event.RunID, JobID: event.JobID, Attempt: event.Attempt}).AttemptID()
	case engine.EventJobFinished:
		if event.Status != engine.StatusManual || !event.AllowedFailure {
			return sink.control.ClearJobActivity(event.RunID, event.JobID)
		}
		activity.State = "optional"
	case engine.EventJobAttemptFinished:
		return sink.control.ClearJobActivity(event.RunID, event.JobID)
	default:
		return nil
	}
	return sink.control.SetJobActivity(activity)
}

func (app *application) controlDetachedRun(ctx context.Context, store *storelocal.Store, id string, plan *engine.Plan) (detachedControl, error) {
	if app.options.detachedRunID == "" {
		return detachedControl{}, nil
	}
	if id != app.options.detachedRunID || !workflow.ValidRunID(id) {
		return detachedControl{}, errors.New("invalid detached worker run identity")
	}
	manualJobs := liveManualJobs(engine.NewPlanSnapshot(plan))
	control, err := store.BeginRunControl(id, manualJobs)
	if err != nil {
		return detachedControl{}, err
	}
	watch, stop := context.WithCancel(ctx)
	finished := make(chan error, 1)
	approvals := make(chan string, len(manualJobs))
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		defer close(approvals)
		for {
			select {
			case <-watch.Done():
				finished <- nil
				return
			case <-ticker.C:
				requested, err := control.Canceled()
				if requested || err != nil {
					app.cancel()
					finished <- err
					return
				}
				jobs, err := control.Approvals()
				if err != nil {
					app.cancel()
					finished <- err
					return
				}
				for _, job := range jobs {
					approvals <- job
				}
			}
		}
	}()
	return detachedControl{handle: control, approvals: approvals, close: func() error {
		stop()
		return errors.Join(<-finished, control.Close())
	}}, nil
}
