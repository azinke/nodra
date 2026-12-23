package engine

import (
	"container/heap"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/secretfiles"
	"github.com/azinke/nodra/pkg/workflow"
)

func (e *engine) Run(ctx context.Context, plan *Plan, options RunOptions) (RunResult, error) {
	if options.RunID != "" && !workflow.ValidRunID(options.RunID) {
		return RunResult{}, fmt.Errorf("run ID %q must be 32 lowercase hexadecimal characters", options.RunID)
	}
	runID := options.RunID
	if runID == "" {
		var err error
		if runID, err = NewRunID(); err != nil {
			return RunResult{}, fmt.Errorf("create run ID: %w", err)
		}
	}
	options.RunID = runID
	if options.SuppressSupersession {
		options.Supersession.NewCommit = false
	}
	setup, err := prepareRun(plan, options)
	if err != nil {
		return RunResult{}, err
	}
	setup.diagnostics = append(setup.diagnostics, plan.diagnostics...)
	options.childApprovals = setup.childApprovals
	var knownIDs map[string]bool
	if options.root == nil {
		knownIDs = map[string]bool{runID: true}
		if err := checkTriggerRunIDs(plan, knownIDs); err != nil {
			return RunResult{}, err
		}
		setup.diagnostics = append(setup.diagnostics, checkUpstreamRuns(plan, nil, runID, e.files.workspaces == nil)...)
	}
	if hasErrors(setup.diagnostics) {
		return RunResult{Outcome: OutcomeFailed, Diagnostics: setup.diagnostics}, nil
	}
	if options.root == nil {
		limit := options.Concurrency
		if limit == 0 {
			limit = runtime.GOMAXPROCS(0)
		}
		options.root = &rootExecution{slots: make(chan struct{}, limit), runIDs: knownIDs}
		if options.Coordinator == nil {
			options.Coordinator = NewCoordinator()
		}
		if options.CoordinationScope == "" {
			id, err := NewRunID()
			if err != nil {
				return RunResult{}, err
			}
			options.CoordinationScope = "tree:" + id
		}
	}

	// Root runs are authenticated by their controller. Child plans, including
	// dynamically generated ones, need an execution digest for later reuse.
	if options.parentRunID != "" || options.Retry != nil && options.Retry.ExecutionDigest != "" {
		digest, err := executionDigest(plan, options)
		if err != nil {
			return RunResult{}, err
		}
		options.executionDigest = digest
		if options.Retry != nil && options.Retry.ExecutionDigest != "" && options.Retry.ExecutionDigest != digest {
			return RunResult{}, errors.New("retry child execution plan changed; start a fresh run")
		}
	}

	for _, planned := range plan.jobs {
		if item, ok := e.files.check(planned.job); ok {
			setup.diagnostics = append(setup.diagnostics, item)
		}
	}
	if hasErrors(setup.diagnostics) {
		return RunResult{Outcome: OutcomeFailed, Diagnostics: setup.diagnostics}, nil
	}

	diagnostics, err := e.recheckBackends(ctx, plan)
	if err != nil {
		return RunResult{}, err
	}
	setup.diagnostics = append(setup.diagnostics, diagnostics...)
	if hasErrors(setup.diagnostics) {
		return RunResult{Outcome: OutcomeFailed, Diagnostics: setup.diagnostics}, nil
	}

	return e.executePlan(ctx, plan, setup, runID, options)
}

// checkTriggerRunIDs rejects pre-assigned child run IDs that repeat within a
// run tree, because run, job, and attempt identities are derived from them.
func checkTriggerRunIDs(plan *Plan, seen map[string]bool) error {
	for _, planned := range plan.jobs {
		if trigger := planned.job.Trigger; trigger != nil && trigger.RunID != "" {
			if seen[trigger.RunID] {
				return fmt.Errorf("job %q reuses run ID %s within the run tree", planned.job.ID, trigger.RunID)
			}
			seen[trigger.RunID] = true
		}
		if planned.child != nil {
			if err := checkTriggerRunIDs(planned.child, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

type runSetup struct {
	limit          int
	plannedByID    map[string]PlannedJob
	approved       map[string]struct{}
	childApprovals map[string][]string
	retryJobs      map[string]RetryJob
	diagnostics    []workflow.Diagnostic
}

func prepareRun(plan *Plan, options RunOptions) (runSetup, error) {
	if plan == nil || len(plan.jobs) == 0 {
		return runSetup{}, errors.New("a non-empty execution plan is required")
	}
	if err := validateCoordinationOptions(options); err != nil {
		return runSetup{}, err
	}
	limit := options.Concurrency
	if limit == 0 {
		limit = runtime.GOMAXPROCS(0)
	}
	if limit < 1 {
		return runSetup{}, errors.New("concurrency must be greater than zero")
	}
	if limit > len(plan.jobs) {
		limit = len(plan.jobs)
	}

	plannedByID := make(map[string]PlannedJob, len(plan.jobs))
	approved := make(map[string]struct{}, len(options.ApprovedManualJobs))
	setup := runSetup{limit: limit, plannedByID: plannedByID, approved: approved, childApprovals: make(map[string][]string)}
	for _, job := range plan.jobs {
		plannedByID[job.job.ID] = job
	}
	if options.Retry != nil {
		if !workflow.ValidRunID(options.Retry.SourceRunID) || options.Retry.SourceRunID == options.RunID {
			return runSetup{}, errors.New("retry source must be a different valid run ID")
		}
		setup.retryJobs = make(map[string]RetryJob, len(options.Retry.Jobs))
		for _, retryJob := range options.Retry.Jobs {
			if _, exists := plannedByID[retryJob.JobID]; !exists {
				return runSetup{}, fmt.Errorf("retry source job %q is not in the current plan", retryJob.JobID)
			}
			if _, duplicate := setup.retryJobs[retryJob.JobID]; duplicate {
				return runSetup{}, fmt.Errorf("retry source contains duplicate job %q", retryJob.JobID)
			}
			success := retryJob.Status == StatusSuccess || retryJob.Status == StatusReused
			if !retryJob.Status.Terminal() ||
				retryJob.ArtifactsPublished && (!success || retryJob.Attempt < 1 || !workflow.ValidRunID(retryJob.ArtifactRunID)) {
				return runSetup{}, fmt.Errorf("retry source has invalid state for job %q", retryJob.JobID)
			}
			if retryJob.Tests != nil {
				copy := *retryJob.Tests
				copy.Failures = append([]TestFailure(nil), retryJob.Tests.Failures...)
				retryJob.Tests = &copy
			}
			setup.retryJobs[retryJob.JobID] = retryJob
		}
		if len(setup.retryJobs) != len(plannedByID) {
			return runSetup{}, errors.New("retry source jobs do not match the current plan")
		}
	}
	for _, id := range options.ApprovedManualJobs {
		job, exists := plannedByID[id]
		if !exists {
			trigger := ""
			for triggerID, planned := range plannedByID {
				if planned.job.Trigger != nil && strings.HasPrefix(id, triggerID+"/") && len(id) > len(triggerID)+1 && len(triggerID) > len(trigger) {
					trigger = triggerID
				}
			}
			if trigger != "" {
				setup.childApprovals[trigger] = append(setup.childApprovals[trigger], strings.TrimPrefix(id, trigger+"/"))
			} else {
				setup.diagnostics = append(setup.diagnostics, errorDiagnostic("run.manual_job.missing", fmt.Sprintf("manual approval refers to unplanned job %q", id), id))
			}
			continue
		}
		if !job.job.Manual {
			setup.diagnostics = append(setup.diagnostics, errorDiagnostic("run.manual_job.not_manual", fmt.Sprintf("job %q is not manual", id), id))
			continue
		}
		if _, duplicate := approved[id]; duplicate {
			setup.diagnostics = append(setup.diagnostics, errorDiagnostic("run.manual_job.duplicate", fmt.Sprintf("job %q was approved more than once", id), id))
			continue
		}
		approved[id] = struct{}{}
	}
	return setup, nil
}

func (e *engine) recheckBackends(ctx context.Context, plan *Plan) ([]workflow.Diagnostic, error) {
	var diagnostics []workflow.Diagnostic
	for _, planned := range plan.jobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if planned.blockedReason != "" {
			continue
		}
		if planned.job.PipelineStatus != nil {
			if e.pipelineStatuses == nil {
				diagnostics = append(diagnostics, errorDiagnostic("run.pipeline_status.provider", "pipeline status jobs require an online PipelineStatusProvider", planned.job.ID))
			}
			continue
		}
		if planned.job.Trigger == nil {
			if planned.fallback && (e.fallbackBackend == "" || e.fallbackBackend != planned.backend || e.hasRunnerForTags(planned.job)) {
				diagnostics = append(diagnostics, errorDiagnostic("run.runner.changed", "automatic fallback is no longer permitted for this job", planned.job.ID))
				continue
			}
			if planned.runner == "" && len(e.runners) > 0 && !planned.fallback {
				diagnostics = append(diagnostics, errorDiagnostic("run.runner.unplanned", "execution requires a plan routed through this engine's runner profiles", planned.job.ID))
				continue
			}
			eligible := e.matchingRunners(planned.job, plan.identity, planned.backend, planned.overridden)
			invalid := false
			for _, name := range planned.candidates {
				if !contains(eligible, name) {
					diagnostics = append(diagnostics, errorDiagnostic("run.runner.changed", "planned runner is unavailable or no longer permitted: "+name, planned.job.ID))
					invalid = true
				}
			}
			if invalid {
				continue
			}
		}
		backend, exists := e.backends[planned.backend]
		if !exists && planned.job.Trigger == nil {
			return nil, fmt.Errorf("planned backend %q is no longer configured", planned.backend)
		}
		checkDiagnostics, err := e.checkJob(ctx, backend, cloneWorkflowJob(planned.job))
		if err != nil {
			return nil, fmt.Errorf("recheck backend %q for job %q: %w", planned.backend, planned.job.ID, err)
		}
		for _, item := range checkDiagnostics {
			if item.JobID == "" {
				item.JobID = planned.job.ID
			}
			diagnostics = append(diagnostics, item)
		}
		checked := map[string]bool{planned.backend: true}
		for _, name := range planned.candidates {
			backendName := e.runners[name].profile.Backend
			if checked[backendName] {
				continue
			}
			checked[backendName] = true
			items, err := e.checkJob(ctx, e.backends[backendName], cloneWorkflowJob(planned.job))
			if err != nil {
				return nil, err
			}
			for _, item := range items {
				if item.JobID == "" {
					item.JobID = planned.job.ID
				}
				diagnostics = append(diagnostics, item)
			}
		}
	}
	return diagnostics, nil
}

func (e *engine) executePlan(ctx context.Context, plan *Plan, setup runSetup, runID string, options RunOptions) (returned RunResult, runErr error) {
	registry := &redactions{}
	limit := setup.limit
	plannedByID := setup.plannedByID
	approved := setup.approved
	retryJobs := setup.retryJobs
	coordinator := options.Coordinator
	if coordinator == nil {
		coordinator = NewCoordinator()
	}
	scope := options.CoordinationScope
	if scope == "" {
		scope = "run:" + runID
	}
	clock := options.Clock
	if clock == nil {
		clock = systemClock{}
	}
	policies := plan.Policies()
	result := RunResult{
		ParentRunID:     options.parentRunID,
		ParentJobID:     options.parentJobID,
		ID:              runID,
		WorkflowName:    plan.Name(),
		ExecutionDigest: options.executionDigest,
		Variables:       plan.Variables(),
		Outcome:         OutcomeSuccess,
		Diagnostics:     append([]workflow.Diagnostic(nil), setup.diagnostics...),
		Jobs:            make([]JobRunResult, len(plan.jobs)),
	}
	if policies != (workflow.Policies{}) {
		result.Policies = &policies
	}

	statuses := make(map[string]JobStatus, len(plan.jobs))
	var waitingManual map[string]bool
	if options.ManualApprovals != nil {
		waitingManual = make(map[string]bool)
	}
	published := make(map[string]JobIdentity)
	resultIndex := make(map[string]int, len(plan.jobs))
	indegree := make(map[string]int, len(plan.jobs))
	dependents := make(map[string][]string, len(plan.jobs))
	ready := make([]string, 0, len(plan.jobs))
	readyHead := 0
	delayElapsed := make(map[string]bool)
	for i, planned := range plan.jobs {
		statuses[planned.job.ID] = StatusPending
		resultIndex[planned.job.ID] = i
		environment := planned.job.Environment
		if environment != nil {
			metadata := *environment
			environment = &metadata
		}
		result.Jobs[i] = JobRunResult{
			Runner:             planned.runner,
			Environment:        environment,
			JobID:              planned.job.ID,
			Description:        planned.job.Description,
			BlockedReason:      planned.blockedReason,
			SkipReason:         planned.job.SkipReason,
			ManualConfirmation: planned.job.ManualConfirmation,
			Status:             StatusPending,
			AllowedFailure:     planned.job.AllowFailure,
		}
	}
	for _, planned := range plan.jobs {
		for _, dependency := range planned.job.Dependencies {
			if _, selected := plannedByID[dependency.JobID]; !selected {
				continue
			}
			indegree[planned.job.ID]++
			dependents[dependency.JobID] = append(dependents[dependency.JobID], planned.job.ID)
		}
		if indegree[planned.job.ID] == 0 {
			ready = append(ready, planned.job.ID)
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var firstErrMu sync.Mutex
	var firstErr error
	recordError := func(err error) {
		if err == nil {
			return
		}
		firstErrMu.Lock()
		defer firstErrMu.Unlock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	releaseResource := func(lease *ResourceLease) {
		if err := lease.Release(); err != nil {
			recordError(fmt.Errorf("release resource group: %w", err))
		}
	}
	superseded := make(chan struct{}, 1)
	unregister, err := coordinator.registerRunContext(
		runCtx, scope, options.Supersession.Ref, options.Supersession.Commit,
		options.Supersession.NewCommit, policies.AutoCancel,
		func() {
			select {
			case superseded <- struct{}{}:
			default:
			}
		},
		recordError,
	)
	if err != nil {
		result.Outcome = OutcomeFailed
		return result, fmt.Errorf("register local run coordination: %w", err)
	}
	registrationOpen := true
	defer func() {
		if registrationOpen {
			if err := unregister(); err != nil {
				runErr = errors.Join(runErr, fmt.Errorf("unregister local run coordination: %w", err))
				returned.Outcome = OutcomeFailed
			}
		}
	}()

	var sequence uint64
	emit := func(event Event) error {
		if e.events == nil {
			return nil
		}
		sequence++
		event.Sequence = sequence
		event.RunID = runID
		event.ParentRunID, event.ParentJobID = options.parentRunID, options.parentJobID
		if event.Message != "" {
			message, _ := registry.filter([]byte(event.Message), true)
			event.Message = string(message)
		}
		if err := e.events.Emit(ctx, event); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
				return nil
			}
			return fmt.Errorf("emit %s event: %w", event.Type, err)
		}
		return nil
	}
	snapshot := NewPlanSnapshot(plan)
	if err := emit(Event{Type: EventRunStarted, Plan: &snapshot, ArtifactScope: e.artifactScope}); err != nil {
		result.Outcome = OutcomeFailed
		return result, err
	}
	for _, item := range plan.diagnostics {
		if item.Severity == workflow.SeverityWarning {
			if err := emit(Event{Type: EventWarning, JobID: item.JobID, Message: item.Message}); err != nil {
				result.Outcome = OutcomeFailed
				return result, err
			}
		}
	}
	executions := make(chan executionResult, limit)
	grants := make(chan resourceGrant, len(plan.jobs))
	admissions := make(chan runnerAdmission, len(plan.jobs))
	slots := &slotCounter{limit: limit, coordinator: coordinator}
	var pendingGrants atomic.Int64
	pendingAdmissions := 0
	delays := make(delayQueue, 0)
	heap.Init(&delays)
	var delayTimer Timer
	var delayTimerDue time.Time
	defer func() {
		if delayTimer != nil {
			delayTimer.Stop()
		}
	}()
	resetDelayTimer := func() <-chan time.Time {
		if len(delays) == 0 {
			if delayTimer != nil {
				delayTimer.Stop()
			}
			delayTimerDue = time.Time{}
			return nil
		}
		due := delays[0].startAt
		if delayTimer == nil {
			delayTimer = clock.NewTimer(max(time.Duration(0), due.Sub(clock.Now())))
			delayTimerDue = due
		} else if !due.Equal(delayTimerDue) {
			if !delayTimer.Stop() {
				select {
				case <-delayTimer.C():
				default:
				}
			}
			delayTimer.Reset(max(time.Duration(0), due.Sub(clock.Now())))
			delayTimerDue = due
		}
		return delayTimer.C()
	}

	running := 0
	terminalCount := 0
	jobCancels := make(map[string]context.CancelFunc, limit)
	waitingResources := make(map[string]uint64)
	waitingCancels := make(map[string]context.CancelFunc)
	pendingCanceled := false
	startedNonInterruptible := false
	interruptibleSuperseded := false
	// warn reports a non-fatal problem both as a run diagnostic and an event.
	warn := func(jobID string, attempt int, message string) {
		redacted, _ := registry.filter([]byte(message), true)
		message = string(redacted)
		result.Diagnostics = append(result.Diagnostics, workflow.Diagnostic{
			Severity: workflow.SeverityWarning, Code: "run.warning", Message: message, JobID: jobID,
		})
		if err := emit(Event{Type: EventWarning, JobID: jobID, Attempt: attempt, Message: message}); err != nil {
			recordError(err)
		}
	}
	hasError := func() bool {
		firstErrMu.Lock()
		defer firstErrMu.Unlock()
		return firstErr != nil
	}
	getError := func() error {
		firstErrMu.Lock()
		defer firstErrMu.Unlock()
		return firstErr
	}
	finish := func(jobID string, status JobStatus, attempt, exitCode int, failure workflow.FailureKind, allowed bool) {
		delete(waitingManual, jobID)
		statuses[jobID] = status
		jobResult := &result.Jobs[resultIndex[jobID]]
		jobResult.Status = status
		jobResult.AllowedFailure = allowed
		terminalCount++
		message := ""
		if status == StatusBlocked {
			message = jobResult.BlockedReason
		}
		recordError(emit(Event{
			Type:               EventJobFinished,
			JobID:              jobID,
			Attempt:            attempt,
			Status:             status,
			ExitCode:           exitCode,
			FailureKind:        failure,
			AllowedFailure:     allowed,
			ManualConfirmation: jobResult.ManualConfirmation,
			ReusedFrom:         jobResult.ReusedFrom,
			Message:            message,
		}))
		if status == StatusFailed && !allowed && policies.AutoCancel.OnJobFailure == workflow.AutoCancelOnJobFailureAll {
			cancel()
		}
		for _, dependent := range dependents[jobID] {
			indegree[dependent]--
			if indegree[dependent] == 0 {
				ready = append(ready, dependent)
			}
		}
	}
	finishWithoutAttempt := func(jobID string, status JobStatus) {
		allowed := result.Jobs[resultIndex[jobID]].AllowedFailure
		if status == StatusCanceled {
			allowed = false
		}
		if status == StatusBlocked {
			allowed = false
		}
		finish(jobID, status, 0, 0, "", allowed)
	}
	for _, planned := range plan.jobs {
		retryJob, exists := retryJobs[planned.job.ID]
		if !exists {
			continue
		}
		switch retryJob.Status {
		case StatusSuccess, StatusReused:
			resultJob := &result.Jobs[resultIndex[retryJob.JobID]]
			resultJob.ReusedFrom = options.Retry.SourceRunID
			resultJob.Tests = retryJob.Tests
			resultJob.AllowedFailure = retryJob.AllowedFailure
			resultJob.ArtifactsPublished = retryJob.ArtifactsPublished
			resultJob.ArtifactRunID = retryJob.ArtifactRunID
			resultJob.ArtifactAttempt = retryJob.Attempt
			if retryJob.ArtifactsPublished {
				published[retryJob.JobID] = JobIdentity{
					RunID: retryJob.ArtifactRunID, JobID: retryJob.JobID, Attempt: retryJob.Attempt,
				}
			}
			finish(retryJob.JobID, StatusReused, 0, 0, "", retryJob.AllowedFailure)
		case StatusFailed, StatusManual:
			if !retryJob.keepTerminal {
				continue
			}
			fallthrough
		default:
			resultJob := &result.Jobs[resultIndex[retryJob.JobID]]
			resultJob.BlockedReason = retryJob.BlockedReason
			resultJob.AllowedFailure = retryJob.AllowedFailure
			finish(retryJob.JobID, retryJob.Status, 0, 0, "", retryJob.AllowedFailure)
		}
	}
	cancelPendingJob := func(jobID string) {
		if waiterID := waitingResources[jobID]; waiterID != 0 {
			coordinator.cancelResourceWaiter(waiterID)
			delete(waitingResources, jobID)
		}
		if cancelWait := waitingCancels[jobID]; cancelWait != nil {
			cancelWait()
			delete(waitingCancels, jobID)
		}
	}
	cancelPending := func(status JobStatus) {
		if pendingCanceled {
			return
		}
		pendingCanceled = true
		for _, planned := range plan.jobs {
			id := planned.job.ID
			if statuses[id] == StatusPending {
				cancelPendingJob(id)
				finishWithoutAttempt(id, status)
			}
		}
	}
	outdatedReuse := make(map[string]bool)
	// warnOutdatedReuse waits for the job to start: a retried job that is skipped
	// or blocked again leaves the reused outputs current.
	warnOutdatedReuse := func(jobID string) {
		for _, dependent := range dependents[jobID] {
			if statuses[dependent] == StatusReused && !outdatedReuse[dependent] {
				outdatedReuse[dependent] = true
				warn(dependent, 0, fmt.Sprintf("reused job %q depends on retried job %q; its outputs are not recomputed", dependent, jobID))
			}
		}
	}
	// published maps each job to the attempt whose artifacts consumers use.
	startExecution := func(admission runnerAdmission) {
		jobID, slot, lease := admission.jobID, admission.slot, admission.lease
		planned := plannedByID[jobID]
		attempt := len(result.Jobs[resultIndex[jobID]].Attempts) + 1
		releaseBeforeStart := func() error {
			var cleanupErr error
			if admission.release != nil {
				if err := admission.release(false); err != nil {
					cleanupErr = errors.Join(errRunnerCleanup, err)
				}
			}
			slot.release()
			if err := lease.Release(); err != nil {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("release resource group: %w", err))
			}
			return cleanupErr
		}
		usesVariableProvider := e.variables != nil && planned.job.Trigger == nil && planned.job.PipelineStatus == nil
		declared := planned
		if usesVariableProvider && len(planned.automatic) > 0 {
			declared.job = cloneWorkflowJob(planned.job)
			for binding := range planned.automatic {
				delete(declared.job.Secrets, binding)
			}
		}
		secrets, err := e.resolveSecrets(runCtx, declared, registry)
		if err != nil {
			recordError(errors.Join(err, releaseBeforeStart()))
			finish(jobID, StatusFailed, 0, 0, workflow.FailureInfrastructure, false)
			return
		}
		output := JobOutput{}
		if e.output != nil {
			preparedOutput, err := e.output(runCtx, JobIdentity{RunID: runID, JobID: jobID, Attempt: attempt})
			if err != nil {
				recordError(errors.Join(fmt.Errorf("prepare output for job %q: %w", jobID, err), releaseBeforeStart()))
				finish(jobID, StatusFailed, 0, 0, workflow.FailureOutput, false)
				return
			}
			output = preparedOutput
		}
		wrappedOutput, tracked := outputWriters(output, func(err error) {
			recordError(fmt.Errorf("write output for job %q: %w", jobID, err))
		})
		wrappedOutput, coverage := coverageOutput(planned.job.Coverage, wrappedOutput)
		wrappedOutput, finalizeOutput := registry.wrap(wrappedOutput)
		var secretFileSet *secretfiles.Set
		if !usesVariableProvider {
			secretFileSet, err = secretfiles.New(secrets, planned.job.SecretFiles)
		}
		if err != nil {
			recordError(errors.Join(fmt.Errorf("prepare secret files for job %q: %w", jobID, err), releaseBeforeStart()))
			finish(jobID, StatusFailed, 0, 0, workflow.FailureInfrastructure, false)
			return
		}
		if err := emit(Event{
			Type: EventJobStarted, JobID: jobID, Attempt: attempt, Status: StatusRunning,
			ManualConfirmation: planned.job.ManualConfirmation,
		}); err != nil {
			if cleanupErr := secretFileSet.Close(); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("remove secret files for job %q: %w", jobID, cleanupErr))
			}
			recordError(errors.Join(err, releaseBeforeStart()))
			finish(jobID, StatusFailed, 0, 0, workflow.FailureInfrastructure, false)
			return
		}
		warnOutdatedReuse(jobID)
		statuses[jobID] = StatusRunning
		result.Jobs[resultIndex[jobID]].Status = StatusRunning
		if admission.runner != "" {
			result.Jobs[resultIndex[jobID]].Runner = admission.runner
		}
		running++
		if !planned.job.Interruptible {
			startedNonInterruptible = true
		}
		jobCtx, jobCancel := context.WithCancel(runCtx)
		jobCancels[jobID] = jobCancel
		identity := JobIdentity{RunID: runID, JobID: jobID, Attempt: attempt}
		var diagnosticMu sync.Mutex
		var diagnosticFlushes []func()
		invocation := JobInvocation{
			DeferDiagnostics: func(flush func()) {
				diagnosticMu.Lock()
				defer diagnosticMu.Unlock()
				if flush != nil {
					diagnosticFlushes = append(diagnosticFlushes, flush)
				}
			},
			Job:     workflow.BindAttempt(planned.job, identity.NumericID(), clock.Now().UTC().Format(time.RFC3339)),
			Attempt: attempt, Identity: identity,
			Secrets: environmentSecrets(secrets, planned.job.SecretFiles), SecretFilePaths: secretFileSet.Paths(),
		}
		producers, inputErr := e.files.producers(planned.job, published, options.upstream)
		jobOptions := options
		if planned.job.Trigger != nil {
			jobOptions.upstream = options.upstream.with(runID, statuses, published)
		}
		go func(jobID string, number int, invocation JobInvocation, output JobOutput, tracked runOutput, finalize func() error, jobCtx context.Context, secretFileSet *secretfiles.Set) {
			started := time.Now()
			var run attemptRun
			var children []RunResult
			if inputErr != nil {
				// Unsatisfiable artifact inputs fail the attempt like a
				// failed artifact restore, without executing the job.
				run.result.FailureKind = workflow.FailureRunnerSystem
				run.warn("%v", inputErr)
			} else {
				if usesVariableProvider {
					var runtimeVariables map[string]RuntimeVariable
					runtimeVariables, run.err = e.runtimeVariables(jobCtx, invocation.Job)
					if run.err == nil && len(planned.automatic) > 0 {
						automatic := planned
						automatic.job = cloneWorkflowJob(planned.job)
						automatic.job.Secrets = make(map[string]string, len(planned.automatic))
						for binding := range planned.automatic {
							conflict := false
							for name := range runtimeVariables {
								if strings.EqualFold(name, binding) && !e.variableOverrides[strings.ToUpper(name)] {
									conflict = true
									break
								}
							}
							if conflict {
								delete(invocation.Job.Secrets, binding)
							} else {
								automatic.job.Secrets[binding] = binding
							}
						}
						var resolved map[string]secret.Value
						resolved, run.err = e.resolveSecrets(jobCtx, automatic, registry)
						for name, value := range resolved {
							secrets[name] = value
						}
					}
					if run.err == nil {
						run.err = e.attemptVariables(&invocation.Job, secrets, runtimeVariables, registry)
					}
					if run.err == nil {
						secretFileSet, run.err = secretfiles.New(secrets, invocation.Job.SecretFiles)
					}
					if run.err == nil {
						invocation.Secrets = environmentSecrets(secrets, invocation.Job.SecretFiles)
						invocation.SecretFilePaths = secretFileSet.Paths()
					}
				}
				if run.err == nil {
					run, children = e.executeExtended(jobCtx, planned, invocation, output, producers, jobOptions, plan.Name(), plan.identity, admission.runner, registry)
				}
			}
			if admission.release != nil {
				quarantine := run.backendInvoked && run.err != nil && !onlyCancellation(run.err)
				releaseErr := admission.release(quarantine)
				if releaseErr != nil && (errors.Is(run.err, context.Canceled) || errors.Is(run.err, context.DeadlineExceeded)) {
					run.warn("runner allocation cleanup: %v", releaseErr)
				}
				if releaseErr != nil {
					run.err = errors.Join(run.err, errRunnerCleanup, releaseErr)
				}
			}
			diagnosticMu.Lock()
			flushes := diagnosticFlushes
			diagnosticFlushes = nil
			diagnosticMu.Unlock()
			for _, flush := range flushes {
				flush()
			}
			if err := secretFileSet.Close(); err != nil {
				run.err = errors.Join(run.err, fmt.Errorf("remove secret files for job %q: %w", jobID, err))
			}
			executionCanceled := jobCtx.Err() != nil
			outputErr := errors.Join(finalize(), tracked.Error())
			if pages := invocation.Job.Pages; pages != nil && e.files.pages && inputErr == nil && run.err == nil && outputErr == nil &&
				!executionCanceled && run.result.ExitCode == 0 && run.result.FailureKind == "" {
				// Only a cleanly succeeded attempt deploys; failing to deploy fails it.
				if err := e.files.publishPages(jobCtx, invocation.Identity, invocation.Job, run.published); err != nil {
					run.warn("%v", err)
					run.result.FailureKind = workflow.FailureRunnerSystem
					executionCanceled = jobCtx.Err() != nil
				}
			}
			var coverageValue *float64
			if coverage != nil {
				var err error
				coverageValue, err = coverage.finish()
				if err != nil {
					run.warn("coverage extraction: %v", err)
				}
			}
			executions <- executionResult{
				runner:   run.runner,
				coverage: coverageValue, children: children,
				jobID: jobID, attempt: number, result: run.result, err: run.err, outputErr: outputErr,
				duration: time.Since(started), slot: slot, lease: lease, canceled: executionCanceled,
				published: run.published, warnings: run.warnings,
			}
		}(jobID, attempt, invocation, wrappedOutput, tracked, finalizeOutput, jobCtx, secretFileSet)
	}

	startAdmission := func(jobID string, slot *slotReservation, lease *ResourceLease) {
		planned := plannedByID[jobID]
		identity := JobIdentity{RunID: runID, JobID: jobID, Attempt: len(result.Jobs[resultIndex[jobID]].Attempts) + 1}
		waitCtx, cancelWait := context.WithCancel(runCtx)
		waitingCancels[jobID] = cancelWait
		pendingAdmissions++
		initial := make(chan struct{})
		var once sync.Once
		probed := func() { once.Do(func() { close(initial) }) }
		go func() {
			admission := e.admitJob(waitCtx, planned, identity, options.root, slots, slot, probed)
			admission.lease = lease
			admissions <- admission
		}()
		<-initial
	}

	runDone := runCtx.Done()
	manualApprovals := options.ManualApprovals
	linkedStops := plan.linkedEnvironmentStops
	receiveApproval := func(id string, open bool) {
		if !open {
			manualApprovals = nil
			for _, job := range plan.jobs {
				if waitingManual[job.job.ID] {
					ready = append(ready, job.job.ID)
				}
			}
			clear(waitingManual)
			return
		}
		_, alreadyApproved := approved[id]
		if planned, exists := plannedByID[id]; exists && planned.job.Manual && !linkedStops[id] && statuses[id] == StatusPending && !alreadyApproved {
			approved[id] = struct{}{}
			result.LiveApprovals = append(result.LiveApprovals, id)
			recordError(emit(Event{Type: EventJobApproved, JobID: id, Status: StatusPending}))
			if waitingManual[id] {
				delete(waitingManual, id)
				ready = append(ready, id)
			}
		}
	}
	for terminalCount < len(plan.jobs) || slots.count() > 0 || pendingGrants.Load() > 0 || pendingAdmissions > 0 {
		if runCtx.Err() != nil {
			cancelPending(StatusCanceled)
			runDone = nil
		}
		if !hasError() && runCtx.Err() == nil {
			for readyHead < len(ready) && runCtx.Err() == nil && !hasError() {
				id := ready[readyHead]
				readyHead++
				if statuses[id] != StatusPending {
					continue
				}
				planned := plannedByID[id]
				if interruptibleSuperseded && planned.job.Interruptible {
					cancelPendingJob(id)
					finishWithoutAttempt(id, StatusCanceled)
					continue
				}
				if planned.job.SkipReason != "" || !dependenciesMatch(planned.job, statuses, result.Jobs, resultIndex, plannedByID) {
					finishWithoutAttempt(id, StatusSkipped)
					continue
				}
				if planned.blockedReason != "" {
					status := StatusBlocked
					if _, isApproved := approved[id]; planned.job.Manual && planned.job.AllowFailure && !isApproved {
						status = StatusManual
					}
					finishWithoutAttempt(id, status)
					continue
				}
				if planned.job.Manual {
					if _, isApproved := approved[id]; !isApproved {
						if manualApprovals != nil && !linkedStops[id] {
							waitingManual[id] = true
							recordError(emit(Event{Type: EventJobWaiting, JobID: id, Status: StatusManual,
								ManualConfirmation: planned.job.ManualConfirmation}))
							continue
						}
						finishWithoutAttempt(id, StatusManual)
						continue
					}
				}
				if planned.job.Delay > 0 && !delayElapsed[id] {
					heap.Push(&delays, delayedJob{id: id, startAt: clock.Now().Add(planned.job.Delay)})
					delayElapsed[id] = true
					continue
				}
				if planned.job.ResourceGroup != "" {
					waitCtx, cancelWait := context.WithCancel(runCtx)
					waitingCancels[id] = cancelWait
					var reserved *slotReservation
					waiterID := coordinator.enqueueResourceContext(waitCtx, scope, planned.job.ResourceGroup, func() bool {
						reserved = slots.reserve()
						if reserved == nil {
							return false
						}
						pendingGrants.Add(1)
						return true
					}, func(lease *ResourceLease) {
						grants <- resourceGrant{jobID: id, slot: reserved, lease: lease, waitCanceled: cancelWait}
					}, func(err error) {
						if waitCtx.Err() != nil && errors.Is(err, waitCtx.Err()) {
							return
						}
						recordError(fmt.Errorf("acquire resource group for job %q: %w", id, err))
					})
					waitingResources[id] = waiterID
					continue
				}
				startAdmission(id, nil, nil)
			}
			if readyHead == len(ready) {
				ready = ready[:0]
				readyHead = 0
			}
		}

		if terminalCount == len(plan.jobs) && slots.count() == 0 && pendingGrants.Load() == 0 && pendingAdmissions == 0 {
			break
		}
		if len(waitingManual) != 0 && len(ready) == 0 && running == 0 &&
			len(delays) == 0 && len(waitingResources) == 0 && pendingGrants.Load() == 0 && pendingAdmissions == 0 {
			blocking := false
			for id := range waitingManual {
				if !plannedByID[id].job.AllowFailure {
					blocking = true
					break
				}
			}
			if !blocking {
				select {
				case id, open := <-manualApprovals:
					receiveApproval(id, open)
					continue
				default:
				}
				// Optional jobs can be played while other work is active,
				// but never keep an otherwise finished run alive.
				for _, job := range plan.jobs {
					id := job.job.ID
					if waitingManual[id] && statuses[id] == StatusPending {
						finishWithoutAttempt(id, StatusManual)
					}
				}
				clear(waitingManual)
				continue
			}
		}
		timerC := resetDelayTimer()
		select {
		case id, open := <-manualApprovals:
			receiveApproval(id, open)
		case execution := <-executions:
			running--
			if cancelJob := jobCancels[execution.jobID]; cancelJob != nil {
				cancelJob()
				delete(jobCancels, execution.jobID)
			}
			delete(waitingResources, execution.jobID)
			releaseResource(execution.lease)
			execution.slot.release()
			// Only the latest attempt's artifacts count, as with GitLab retries.
			delete(published, execution.jobID)
			if execution.published {
				published[execution.jobID] = JobIdentity{RunID: runID, JobID: execution.jobID, Attempt: execution.attempt}
			}
			for _, message := range execution.warnings {
				warn(execution.jobID, execution.attempt, message)
			}
			if !processExecution(execution, plannedByID, resultIndex, statuses, &result, emit, recordError,
				func() bool { return runCtx.Err() == nil && !hasError() }, finish) {
				ready = append(ready, execution.jobID)
			}
		case grant := <-grants:
			pendingGrants.Add(-1)
			delete(waitingResources, grant.jobID)
			delete(waitingCancels, grant.jobID)
			grant.waitCanceled()
			if statuses[grant.jobID] != StatusPending || runCtx.Err() != nil || hasError() {
				releaseResource(grant.lease)
				grant.slot.release()
				continue
			}
			startAdmission(grant.jobID, grant.slot, grant.lease)
		case admission := <-admissions:
			pendingAdmissions--
			if cancelWait := waitingCancels[admission.jobID]; cancelWait != nil {
				cancelWait()
				delete(waitingCancels, admission.jobID)
			}
			if admission.err != nil {
				failed := !onlyCancellation(admission.err) ||
					(statuses[admission.jobID] == StatusPending && runCtx.Err() == nil && !errors.Is(admission.err, context.Canceled))
				if failed {
					recordError(fmt.Errorf("acquire runner %q for job %q: %w", plannedByID[admission.jobID].runner, admission.jobID, admission.err))
				} else if admission.err != context.Canceled && admission.err != context.DeadlineExceeded {
					warn(admission.jobID, 0, fmt.Sprintf("runner admission: %v", admission.err))
				}
				releaseResource(admission.lease)
				if statuses[admission.jobID] == StatusPending {
					if !failed {
						finishWithoutAttempt(admission.jobID, StatusCanceled)
					} else {
						finish(admission.jobID, StatusFailed, 0, 0, workflow.FailureInfrastructure, false)
					}
				}
				continue
			}
			if statuses[admission.jobID] != StatusPending || runCtx.Err() != nil || hasError() {
				if admission.release != nil {
					if err := admission.release(false); err != nil {
						recordError(errors.Join(errRunnerCleanup, err))
					}
				}
				admission.slot.release()
				releaseResource(admission.lease)
				continue
			}
			startExecution(admission)
		case <-timerC:
			delayTimerDue = time.Time{}
			promoteDue(&delays, clock.Now(), func(id string) {
				if statuses[id] == StatusPending {
					ready = append(ready, id)
				}
			})
		case <-superseded:
			switch policies.AutoCancel.OnNewCommit {
			case workflow.AutoCancelConservative:
				if !startedNonInterruptible {
					cancel()
				}
			case workflow.AutoCancelInterruptible:
				interruptibleSuperseded = true
				for _, planned := range plan.jobs {
					id := planned.job.ID
					if !planned.job.Interruptible {
						continue
					}
					switch statuses[id] {
					case StatusRunning:
						if cancelJob := jobCancels[id]; cancelJob != nil {
							cancelJob()
						}
					case StatusPending:
						cancelPendingJob(id)
						finishWithoutAttempt(id, StatusCanceled)
					}
				}
			}
		case <-runDone:
			cancelPending(StatusCanceled)
			runDone = nil
		}
	}

	if err := e.files.finish(ctx, runID); err != nil {
		warn("", 0, fmt.Sprintf("release run workspaces: %v", err))
	}
	registrationOpen = false
	if err := unregister(); err != nil {
		recordError(fmt.Errorf("unregister local run coordination: %w", err))
	}
	result.Outcome = outcomeFor(result.Jobs, ctx.Err() != nil, getError() != nil)
	if result.Outcome == OutcomeSuccess && len(plan.environmentStops) != 0 {
		for _, job := range result.Jobs {
			if plan.environmentStops[job.JobID] && job.Status != StatusSuccess {
				result.Outcome = OutcomeFailed
				break
			}
		}
	}
	if err := emit(Event{Type: EventRunFinished, Outcome: result.Outcome}); err != nil {
		recordError(err)
		result.Outcome = OutcomeFailed
	}
	return result, registry.sanitize(getError())
}

func processExecution(
	execution executionResult,
	plannedByID map[string]PlannedJob,
	resultIndex map[string]int,
	statuses map[string]JobStatus,
	result *RunResult,
	emit func(Event) error,
	recordError func(error),
	canRetry func() bool,
	finish func(string, JobStatus, int, int, workflow.FailureKind, bool),
) bool {
	index := resultIndex[execution.jobID]
	planned := plannedByID[execution.jobID]
	jobResult := &result.Jobs[index]
	if execution.runner != "" {
		jobResult.Runner = execution.runner
	}
	jobResult.Coverage = execution.coverage
	result.Children = append(result.Children, execution.children...)
	identity := JobIdentity{RunID: result.ID, JobID: execution.jobID, Attempt: execution.attempt}
	failure := execution.result.FailureKind
	if failure == "" && execution.result.ExitCode != 0 {
		failure = workflow.FailureScript
	}
	status := StatusSuccess
	switch {
	case execution.result.childOutcome == OutcomeIncomplete:
		if execution.result.childBlockedReason != "" {
			status = StatusBlocked
			jobResult.BlockedReason = execution.result.childBlockedReason
		} else {
			status = StatusManual
		}
	case execution.err != nil && !onlyCancellation(execution.err):
		status = StatusFailed
		failure = workflow.FailureInfrastructure
		recordError(fmt.Errorf("execute job %q: %w", execution.jobID, execution.err))
	case execution.outputErr != nil:
		status = StatusFailed
		failure = workflow.FailureOutput
		recordError(fmt.Errorf("write output for job %q: %w", execution.jobID, execution.outputErr))
	case execution.err != nil && (errors.Is(execution.err, context.Canceled) || errors.Is(execution.err, context.DeadlineExceeded)):
		status = StatusCanceled
		failure = workflow.FailureCanceled
	case execution.canceled:
		status = StatusCanceled
		failure = workflow.FailureCanceled
	case execution.result.pipelineStatus != "":
		status = execution.result.pipelineStatus
		if status == StatusCanceled {
			failure = workflow.FailureCanceled
		}
	case failure != "" || execution.result.ExitCode != 0:
		status = StatusFailed
		if failure != workflow.FailureScript && failure != workflow.FailureJobTimeout &&
			failure != workflow.FailureUnknown && failure != workflow.FailureRunnerSystem {
			recordError(fmt.Errorf("backend returned unsupported failure kind %q for job %q", failure, execution.jobID))
			failure = workflow.FailureInfrastructure
		}
	}
	allowed := planned.job.AllowFailure
	if status == StatusCanceled || status == StatusBlocked || failure == workflow.FailureInfrastructure || failure == workflow.FailureOutput {
		allowed = false
	}
	if !planned.job.AllowFailure && status == StatusFailed && execution.err == nil && execution.outputErr == nil &&
		!execution.canceled && failure == workflow.FailureScript &&
		containsExitCode(planned.job.AllowFailureExitCodes, execution.result.ExitCode) {
		allowed = true
	}
	jobResult.Attempts = append(jobResult.Attempts, AttemptResult{
		Tests: execution.result.Tests,
		ID:    identity.AttemptID(), Number: execution.attempt, ExitCode: execution.result.ExitCode,
		Duration: execution.duration, FailureKind: failure,
	})
	jobResult.ArtifactsPublished = execution.published
	jobResult.Tests = execution.result.Tests
	if execution.published {
		jobResult.ArtifactRunID = result.ID
		jobResult.ArtifactAttempt = execution.attempt
	}
	if err := emit(Event{
		Type: EventJobAttemptFinished, JobID: execution.jobID, Attempt: execution.attempt,
		Status: status, ExitCode: execution.result.ExitCode, Duration: execution.duration, FailureKind: failure,
	}); err != nil {
		recordError(err)
		status = StatusFailed
		allowed = false
	}

	if status == StatusFailed && execution.err == nil && execution.outputErr == nil &&
		!execution.canceled && execution.attempt <= planned.job.Retries && canRetry() &&
		retryMatches(planned.job, failure, execution.result.ExitCode) {
		statuses[execution.jobID] = StatusPending
		jobResult.Status = StatusPending
		return false
	}
	finish(execution.jobID, status, execution.attempt, execution.result.ExitCode, failure, allowed)
	return true
}

func retryMatches(job workflow.Job, kind workflow.FailureKind, exitCode int) bool {
	if job.RetryPolicy == nil {
		return kind == workflow.FailureScript
	}
	policy := job.RetryPolicy
	if kind == workflow.FailureScript && containsExitCode(policy.ExitCodes, exitCode) {
		return true
	}
	for _, retryKind := range policy.When {
		if retryKind == kind {
			return true
		}
	}
	return false
}

func containsExitCode(codes []int, code int) bool {
	for _, candidate := range codes {
		if candidate == code {
			return true
		}
	}
	return false
}

func finalFailureKind(job *JobRunResult) workflow.FailureKind {
	if len(job.Attempts) == 0 {
		return ""
	}
	return job.Attempts[len(job.Attempts)-1].FailureKind
}

func dependenciesMatch(
	job workflow.Job,
	statuses map[string]JobStatus,
	results []JobRunResult,
	resultIndex map[string]int,
	planned map[string]PlannedJob,
) bool {
	hasAnyOf := false
	anySatisfied := false
	for _, dependency := range job.Dependencies {
		_, exists := planned[dependency.JobID]
		if !exists {
			if dependency.Optional {
				continue
			}
			if dependency.AnyOf {
				hasAnyOf = true
				continue
			}
			return false
		}
		status := statuses[dependency.JobID]
		allowedFailure := results[resultIndex[dependency.JobID]].AllowedFailure
		satisfied := DependencySatisfied(dependency.Condition, status, allowedFailure)
		if dependency.AnyOf {
			hasAnyOf = true
			anySatisfied = anySatisfied || satisfied
		} else if !satisfied {
			return false
		}
	}
	return !hasAnyOf || anySatisfied
}

func outcomeFor(jobs []JobRunResult, canceled, infrastructureFailure bool) RunOutcome {
	if canceled {
		return OutcomeCanceled
	}
	if infrastructureFailure {
		return OutcomeFailed
	}
	incomplete := false
	for _, job := range jobs {
		switch job.Status {
		case StatusFailed:
			if !job.AllowedFailure {
				return OutcomeFailed
			}
		case StatusManual:
			if !job.AllowedFailure {
				incomplete = true
			}
		case StatusBlocked:
			incomplete = true
		}
	}
	if canceled {
		return OutcomeCanceled
	}
	for _, job := range jobs {
		if job.Status == StatusCanceled {
			return OutcomeCanceled
		}
	}
	if incomplete {
		return OutcomeIncomplete
	}
	return OutcomeSuccess
}

// NewRunID returns a fresh random run identity for RunOptions.RunID.
func NewRunID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
