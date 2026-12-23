package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/workflow"
)

// fileTransfer owns the per-attempt workspace lifecycle: it prepares the
// workspace, restores caches and producer artifacts into it, then publishes
// artifacts, saves caches and releases it after the backend has run. It
// decides ordering, conditions and failure classification; the FileStore
// only moves files.
type fileTransfer struct {
	sources          SourcePreparer
	workspaces       WorkspaceProvider
	files            FileStore
	projectArtifacts ProjectArtifactRestorer
	pages            bool
}

func transfersFiles(job workflow.Job) bool {
	return len(job.Caches) > 0 || job.Artifacts != nil &&
		(len(job.Artifacts.Paths) > 0 || len(job.Artifacts.DotenvReports) > 0 || len(job.Artifacts.Reports) > 0 ||
			len(job.Artifacts.DotenvInputs) > 0 || len(job.Artifacts.Producers) > 0 ||
			len(job.Artifacts.Upstream) > 0)
}

// check rejects jobs whose artifacts, caches or Pages cannot be honored.
func (transfer *fileTransfer) check(job workflow.Job) (workflow.Diagnostic, bool) {
	if item, ok := transfer.checkProjectArtifacts(job); ok {
		return item, true
	}
	if job.Trigger != nil && job.Trigger.Source != nil {
		if _, ok := transfer.files.(ArtifactReader); !ok {
			return errorDiagnostic("run.trigger.files", "deferred child workflows require an artifact-reading file store", job.ID), true
		}
	}
	if transfer.workspaces != nil && transfer.files == nil && transfersFiles(job) {
		return errorDiagnostic("run.files.store", "artifacts and caches require a file store", job.ID), true
	}
	if job.Pages != nil && transfer.pages && transfer.workspaces != nil {
		if _, ok := transfer.files.(PagesPublisher); !ok {
			return errorDiagnostic("run.pages.store", "Pages deployment requires a file store that publishes Pages", job.ID), true
		}
	}
	return workflow.Diagnostic{}, false
}

func (transfer *fileTransfer) checkProjectArtifacts(job workflow.Job) (workflow.Diagnostic, bool) {
	if job.Artifacts == nil || len(job.Artifacts.Projects) == 0 {
		return workflow.Diagnostic{}, false
	}
	if transfer.workspaces == nil {
		return errorDiagnostic("plan.artifact.project.isolation", "project artifacts require isolated workspaces", job.ID), true
	}
	if transfer.projectArtifacts == nil {
		return errorDiagnostic("plan.artifact.project.provider", "project artifacts require a configured restorer", job.ID), true
	}
	return workflow.Diagnostic{}, false
}

// checkPages warns when deployment is disabled and rejects enabled
// deployments without isolated workspaces.
func (transfer *fileTransfer) checkPages(job workflow.Job) (workflow.Diagnostic, bool) {
	switch {
	case job.Pages == nil:
		return workflow.Diagnostic{}, false
	case !transfer.pages:
		return workflow.Diagnostic{
			Severity: workflow.SeverityWarning, Code: "plan.pages.disabled",
			Message: "local Pages deployment is disabled; the Pages job will not deploy a site", JobID: job.ID,
		}, true
	case transfer.workspaces == nil:
		return errorDiagnostic("plan.pages.isolation", "Pages deployment requires isolated workspaces, which publish the job artifacts", job.ID), true
	}
	return workflow.Diagnostic{}, false
}

// publishPages deploys the site of an attempt that succeeded after
// publishing its artifacts. An attempt without artifacts cannot deploy.
func (transfer *fileTransfer) publishPages(ctx context.Context, identity JobIdentity, job workflow.Job, published bool) error {
	if !published {
		return fmt.Errorf("no artifacts were published, so Pages directory %q cannot be deployed", job.Pages.Publish)
	}
	publisher, ok := transfer.files.(PagesPublisher)
	if !ok {
		return errors.New("the file store does not publish Pages")
	}
	if err := publisher.PublishPages(ctx, identity, *job.Pages); err != nil {
		return fmt.Errorf("deploy Pages: %w", err)
	}
	return nil
}

// sharedWarning explains that a shared workspace makes transfers implicit.
func (transfer *fileTransfer) sharedWarning(jobs []workflow.Job) (workflow.Diagnostic, bool) {
	if transfer.workspaces != nil {
		return workflow.Diagnostic{}, false
	}
	for _, job := range jobs {
		if transfersFiles(job) {
			return workflow.Diagnostic{
				Severity: workflow.SeverityWarning,
				Code:     "plan.files.shared",
				Message:  "jobs share one workspace, so artifacts and caches are not transferred and jobs see each other's files",
			}, true
		}
	}
	return workflow.Diagnostic{}, false
}

// producers lists the attempts whose artifacts a job consumes: upstream
// producers first, then local ones in declared order. Local producers that
// did not publish (skipped, manual, failed) are omitted; upstream producers
// must have succeeded and published (see upstreamRuns.resolve).
func (transfer *fileTransfer) producers(job workflow.Job, published map[string]JobIdentity, upstream upstreamRuns) ([]JobIdentity, error) {
	if transfer.workspaces == nil || job.Artifacts == nil {
		return nil, nil
	}
	identities, err := upstream.resolve(job)
	if err != nil {
		return nil, err
	}
	for _, producer := range job.Artifacts.Producers {
		if identity, ok := published[producer]; ok {
			identities = append(identities, identity)
		}
	}
	return identities, nil
}

// attemptRun is the outcome of one attempt, including its workspace stages.
type attemptRun struct {
	runner         string
	result         JobResult
	err            error
	published      bool
	warnings       []string
	backendInvoked bool
}

func (run *attemptRun) warn(format string, args ...any) {
	run.warnings = append(run.warnings, fmt.Sprintf(format, args...))
}

func needsWritableWorkspace(backend Backend, job workflow.Job, list []workflow.Command) bool {
	checker, ok := backend.(WritableWorkspaceBackend)
	if !ok {
		return false
	}
	for _, command := range list {
		check := workflow.CloneJob(job)
		check.Action, check.Steps, check.Hooks = command, nil, nil
		if checker.NeedsWritableWorkspace(check) {
			return true
		}
	}
	return false
}

func usesContainerWorkspace(backend Backend, job workflow.Job, list []workflow.Command) bool {
	checker, ok := backend.(ContainerWorkspaceBackend)
	if !ok {
		return false
	}
	for _, command := range list {
		check := workflow.CloneJob(job)
		check.Action, check.Steps, check.Hooks = command, nil, nil
		if checker.UsesContainerWorkspace(check) {
			return true
		}
	}
	return false
}

func hookCommands(job workflow.Job, hooks []workflow.Command) []workflow.Command {
	result := make([]workflow.Command, 0, len(hooks))
	for _, hook := range hooks {
		result = append(result, inheritedCommand(job.Action, hook))
	}
	return result
}

// run executes an attempt in its own workspace. Workspace preparation errors
// are infrastructure errors. Artifact transfer errors fail only the attempt,
// as runner system failures. Cache and cleanup errors are warnings.
func (transfer *fileTransfer) run(ctx context.Context, backend Backend, invocation JobInvocation, output JobOutput, producers []JobIdentity, registry *redactions) attemptRun {
	if transfer.workspaces == nil {
		var run attemptRun
		job := invocation.Job
		if job.Hooks != nil {
			for _, command := range job.Hooks.PreBuild {
				hook := invocation
				hook.Job = workflow.CloneJob(job)
				hook.Job.Action = inheritedCommand(job.Action, command)
				hook.Job.Steps, hook.Job.Hooks = nil, nil
				previouslyInvoked := run.backendInvoked
				run.result, run.err = backend.Execute(ctx, hook, output)
				if errors.Is(run.err, ErrExecutionNotStarted) {
					run.backendInvoked = previouslyInvoked
				} else {
					run.backendInvoked = true
				}
				if run.err != nil || run.result.ExitCode != 0 || run.result.FailureKind != "" {
					return run
				}
			}
		}
		result, err := backend.Execute(ctx, invocation, output)
		run.result, run.err = result, err
		run.backendInvoked = run.backendInvoked || !errors.Is(err, ErrExecutionNotStarted)
		if run.err == nil && run.result.ExitCode == 0 && run.result.FailureKind == "" && job.Hooks != nil {
			mainResult := run.result
			for _, command := range job.Hooks.PostBuild {
				hook := invocation
				hook.Job = workflow.CloneJob(job)
				hook.Job.Action = inheritedCommand(job.Action, command)
				hook.Job.Steps, hook.Job.Hooks = nil, nil
				run.result, run.err = backend.Execute(ctx, hook, output)
				if run.err != nil || run.result.ExitCode != 0 || run.result.FailureKind != "" {
					break
				}
			}
			run.result.Tests = mainResult.Tests
		}
		registry.testSummary(result.Tests)
		return run
	}
	var run attemptRun
	workspace, err := transfer.workspaces.Prepare(ctx, invocation.Identity)
	if err != nil {
		run.err = fmt.Errorf("prepare workspace: %w", err)
		return run
	}
	root := workspace.Path()
	invocation.Workspace = root
	job := invocation.Job
	containerCommands := commands(job)
	if job.Hooks != nil {
		for _, hooks := range [][]workflow.Command{
			job.Hooks.PreGetSources, job.Hooks.PostGetSources, job.Hooks.PreBuild, job.Hooks.PostBuild,
		} {
			containerCommands = append(containerCommands, hookCommands(job, hooks)...)
		}
	}
	invocation.ContainerWorkspace = usesContainerWorkspace(backend, job, containerCommands)
	if recorder, ok := workspace.(ContainerRuntimeRecorder); ok {
		invocation.RecordContainerRuntime = recorder.RecordContainerRuntime
	}

	if job.Hooks != nil && needsWritableWorkspace(backend, job, hookCommands(job, job.Hooks.PreGetSources)) {
		if preparer, ok := workspace.(WorkspaceExecutionPreparer); ok {
			if err := preparer.PrepareExecution(ctx); err != nil {
				run.err = fmt.Errorf("prepare workspace for pre-source hooks: %w", err)
			}
		}
	}
	if run.err == nil && job.Hooks != nil {
		for _, command := range job.Hooks.PreGetSources {
			hook := invocation
			hook.Job = workflow.CloneJob(job)
			hook.Job.Action = inheritedCommand(job.Action, command)
			hook.Job.Steps, hook.Job.Hooks = nil, nil
			previouslyInvoked := run.backendInvoked
			run.result, run.err = backend.Execute(ctx, hook, output)
			if errors.Is(run.err, ErrExecutionNotStarted) {
				run.backendInvoked = previouslyInvoked
			} else {
				run.backendInvoked = true
			}
			if run.err != nil || run.result.ExitCode != 0 || run.result.FailureKind != "" {
				break
			}
		}
	}
	if run.err == nil && run.result.ExitCode == 0 && run.result.FailureKind == "" && transfer.sources != nil {
		if err := transfer.sources.PrepareSources(ctx, invocation, output); err != nil {
			run.err = fmt.Errorf("prepare sources: %w", err)
		}
	}
	if run.err == nil && run.result.ExitCode == 0 && run.result.FailureKind == "" &&
		job.Hooks != nil && needsWritableWorkspace(backend, job, hookCommands(job, job.Hooks.PostGetSources)) {
		if preparer, ok := workspace.(WorkspaceExecutionPreparer); ok {
			if err := preparer.PrepareExecution(ctx); err != nil {
				run.err = fmt.Errorf("prepare workspace for post-source hooks: %w", err)
			}
		}
	}
	if run.err == nil && run.result.ExitCode == 0 && run.result.FailureKind == "" && job.Hooks != nil {
		for _, command := range job.Hooks.PostGetSources {
			hook := invocation
			hook.Job = workflow.CloneJob(job)
			hook.Job.Action = inheritedCommand(job.Action, command)
			hook.Job.Steps, hook.Job.Hooks = nil, nil
			previouslyInvoked := run.backendInvoked
			run.result, run.err = backend.Execute(ctx, hook, output)
			if errors.Is(run.err, ErrExecutionNotStarted) {
				run.backendInvoked = previouslyInvoked
			} else {
				run.backendInvoked = true
			}
			if run.err != nil || run.result.ExitCode != 0 || run.result.FailureKind != "" {
				break
			}
		}
	}
	if run.err != nil || run.result.ExitCode != 0 || run.result.FailureKind != "" {
		// Failed hooks/source preparation must not restore or execute sources.
	} else if err := transfer.prepareInputs(ctx, &invocation, producers, root, &run); err != nil {
		run.warn("%v", err)
		run.result = JobResult{FailureKind: workflow.FailureRunnerSystem}
	} else {
		job = invocation.Job
		list := commands(job)
		if job.Hooks != nil {
			list = append(list, hookCommands(job, job.Hooks.PreBuild)...)
			list = append(list, hookCommands(job, job.Hooks.PostBuild)...)
		}
		if needsWritableWorkspace(backend, job, list) {
			if preparer, ok := workspace.(WorkspaceExecutionPreparer); ok {
				if err := preparer.PrepareExecution(ctx); err != nil {
					run.err = fmt.Errorf("prepare workspace for execution: %w", err)
				}
			}
		}
		if run.err == nil && job.Hooks != nil {
			for _, command := range job.Hooks.PreBuild {
				hook := invocation
				hook.Job = workflow.CloneJob(job)
				hook.Job.Action = inheritedCommand(job.Action, command)
				hook.Job.Steps, hook.Job.Hooks = nil, nil
				previouslyInvoked := run.backendInvoked
				run.result, run.err = backend.Execute(ctx, hook, output)
				if errors.Is(run.err, ErrExecutionNotStarted) {
					run.backendInvoked = previouslyInvoked
				} else {
					run.backendInvoked = true
				}
				if run.err != nil || run.result.ExitCode != 0 || run.result.FailureKind != "" {
					break
				}
			}
		}
	}
	if run.err == nil && run.result.ExitCode == 0 && run.result.FailureKind == "" {
		job = invocation.Job
		previouslyInvoked := run.backendInvoked
		run.result, run.err = backend.Execute(ctx, invocation, output)
		if errors.Is(run.err, ErrExecutionNotStarted) {
			run.backendInvoked = previouslyInvoked
		} else {
			run.backendInvoked = true
		}
	}
	if run.err == nil && run.result.ExitCode == 0 && run.result.FailureKind == "" && job.Hooks != nil {
		mainResult := run.result
		for _, command := range job.Hooks.PostBuild {
			hook := invocation
			hook.Job = workflow.CloneJob(job)
			hook.Job.Action = inheritedCommand(job.Action, command)
			hook.Job.Steps, hook.Job.Hooks = nil, nil
			previouslyInvoked := run.backendInvoked
			run.result, run.err = backend.Execute(ctx, hook, output)
			if errors.Is(run.err, ErrExecutionNotStarted) {
				run.backendInvoked = previouslyInvoked
			} else {
				run.backendInvoked = true
			}
			if run.err != nil || run.result.ExitCode != 0 || run.result.FailureKind != "" {
				break
			}
		}
		run.result.Tests = mainResult.Tests
	}

	registry.testSummary(run.result.Tests)
	condition := attemptCondition(run.result, run.err, ctx.Err() != nil)
	if condition != "" {
		if job.Artifacts != nil {
			var patterns []string
			for _, report := range job.Artifacts.Reports {
				if report.Type == "junit" {
					patterns = append(patterns, report.Paths...)
				}
			}
			if len(patterns) > 0 {
				var reportErr error
				run.result.Tests, reportErr = artifact.ReadJUnitReportsWithTextFilter(ctx, root, patterns, registry.textPrefix)
				if reportErr != nil {
					run.warn("JUnit summary: %v", reportErr)
				}
			}
		}
		published, err := transfer.publish(ctx, invocation.Identity, job, root, condition)
		run.published = published
		if err != nil {
			run.warn("%v", err)
			if condition == artifact.OnSuccess && !errors.Is(err, ErrEntriesSkipped) {
				run.result.FailureKind = workflow.FailureRunnerSystem
				condition = artifact.OnFailure
			}
		}
		transfer.saveCaches(ctx, job, root, condition, &run)
	}

	if errors.Is(run.err, ErrWorkspaceBusy) {
		run.warn("left workspace %s for pruning: %v", root, run.err)
		return run
	}
	failed := run.err != nil || run.result.ExitCode != 0 || run.result.FailureKind != "" || ctx.Err() != nil
	kept, err := workspace.Release(context.WithoutCancel(ctx), failed)
	if err != nil {
		run.warn("release workspace %s: %v", root, err)
	} else if kept {
		run.warn("kept failed workspace %s", root)
	}
	return run
}

func (transfer *fileTransfer) prepareInputs(ctx context.Context, invocation *JobInvocation, producers []JobIdentity, root string, run *attemptRun) error {
	transfer.restoreCaches(ctx, invocation.Job, root, run)
	spec := invocation.Job.Artifacts
	var inherited map[string]string
	if spec != nil && len(spec.Projects) > 0 {
		withVariables, supported := transfer.projectArtifacts.(ProjectArtifactVariablesRestorer)
		for _, source := range spec.Projects {
			var err error
			if supported {
				var variables map[string]string
				variables, err = withVariables.RestoreProjectArtifactsWithVariables(ctx, source, root)
				if len(variables) > 0 {
					if inherited == nil {
						inherited = make(map[string]string, len(variables))
					}
					maps.Copy(inherited, variables)
				}
			} else {
				err = transfer.projectArtifacts.RestoreProjectArtifacts(ctx, source, root)
			}
			if err != nil {
				return fmt.Errorf("restore project artifact %q of %q on ref %q: %w", source.JobID, source.Project, source.Ref, err)
			}
		}
	}
	if err := transfer.materialize(ctx, producers, root); err != nil {
		return err
	}
	if spec == nil {
		return nil
	}
	return applyDotenv(ctx, root, dotenvInputs(spec.DotenvInputs, producers), spec.DotenvProtected, inherited, &invocation.Job.Action.Env)
}

// dotenvInputs binds report patterns to the attempts that published them. The
// attempts' start times are not recorded, so any text matches in their place.
func dotenvInputs(patterns []string, producers []JobIdentity) []string {
	var bound []string
	for _, pattern := range patterns {
		if !strings.Contains(pattern, workflow.AttemptIDPlaceholder) {
			bound = append(bound, workflow.BindAttemptValue(pattern, "", "*"))
			continue
		}
		for _, producer := range producers {
			bound = append(bound, workflow.BindAttemptValue(pattern, producer.NumericID(), "*"))
		}
	}
	return bound
}

func applyDotenv(ctx context.Context, root string, patterns, protected []string, variables map[string]string, environment *map[string]string) error {
	if len(patterns) > 0 {
		local, err := artifact.ReadDotenvReports(ctx, root, patterns)
		if err != nil {
			return err
		}
		if variables == nil {
			variables = local
		} else {
			maps.Copy(variables, local)
		}
	}
	if len(variables) == 0 {
		return nil
	}
	protectedNames := make(map[string]bool, len(protected))
	for _, name := range protected {
		protectedNames[name] = true
	}
	if *environment == nil {
		*environment = make(map[string]string)
	}
	for key, value := range variables {
		if !protectedNames[key] {
			(*environment)[key] = value
		}
	}
	return nil
}

// attemptCondition classifies a finished attempt for artifact and cache
// conditions. Timeouts, cancellations and infrastructure errors match none.
func attemptCondition(result JobResult, err error, canceled bool) artifact.When {
	switch {
	case err != nil || canceled:
		return ""
	case result.ExitCode == 0 && result.FailureKind == "":
		return artifact.OnSuccess
	case result.FailureKind == "" || result.FailureKind == workflow.FailureScript:
		return artifact.OnFailure
	default:
		return ""
	}
}

func conditionMatches(when artifact.When, condition artifact.When) bool {
	if when == "" {
		when = artifact.OnSuccess
	}
	return when == artifact.Always || when == condition
}

func (transfer *fileTransfer) materialize(ctx context.Context, producers []JobIdentity, root string) error {
	for _, producer := range producers {
		if err := transfer.files.RestoreArtifacts(ctx, producer, root); err != nil {
			return fmt.Errorf("restore artifacts of %q: %w", producer.JobID, err)
		}
	}
	return nil
}

func (transfer *fileTransfer) publish(ctx context.Context, identity JobIdentity, job workflow.Job, root string, condition artifact.When) (bool, error) {
	spec := job.Artifacts
	if spec == nil {
		return false, nil
	}
	includePaths := (len(spec.Paths) > 0 || spec.Untracked) && conditionMatches(spec.When, condition)
	if !includePaths && len(spec.DotenvReports) == 0 && len(spec.Reports) == 0 {
		return false, nil
	}
	output := *spec
	if !includePaths {
		output.Paths, output.Exclude = nil, nil
	}
	output.When = artifact.Always
	published, err := transfer.files.PublishArtifacts(ctx, identity, output, root)
	if err != nil {
		return published && errors.Is(err, ErrEntriesSkipped), fmt.Errorf("publish artifacts: %w", err)
	}
	return published, nil
}

// restoreCaches restores each pulled cache from its key, or else from the
// first of its fallback keys that exists.
func (transfer *fileTransfer) restoreCaches(ctx context.Context, job workflow.Job, root string, run *attemptRun) {
	for _, spec := range job.Caches {
		if !spec.Pulls() {
			continue
		}
		for _, key := range append([]string{spec.Key}, spec.FallbackKeys...) {
			found, err := transfer.files.RestoreCache(ctx, key, root)
			if err != nil {
				run.warn("restore cache %q: %v", key, err)
				break
			}
			if found {
				break
			}
		}
	}
}

func (transfer *fileTransfer) saveCaches(ctx context.Context, job workflow.Job, root string, condition artifact.When, run *attemptRun) {
	for _, spec := range job.Caches {
		if !spec.Pushes() || !conditionMatches(spec.When, condition) {
			continue
		}
		if err := transfer.files.SaveCache(ctx, spec, root); err != nil {
			run.warn("save cache %q: %v", spec.Key, err)
		}
	}
}

func (transfer *fileTransfer) finish(ctx context.Context, runID string) error {
	if transfer.workspaces == nil {
		return nil
	}
	return transfer.workspaces.Finish(context.WithoutCancel(ctx), runID)
}
