package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

func (e *engine) Run(ctx context.Context, plan *Plan, options RunOptions) (RunResult, error) {
	setup, err := prepareRun(plan, options)
	if err != nil {
		return RunResult{}, err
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

	runID, err := newRunID()
	if err != nil {
		return RunResult{}, fmt.Errorf("create run ID: %w", err)
	}
	return e.executePlan(ctx, plan, setup, runID)
}

type runSetup struct {
	limit       int
	plannedByID map[string]PlannedJob
	approved    map[string]struct{}
	diagnostics []workflow.Diagnostic
}

func prepareRun(plan *Plan, options RunOptions) (runSetup, error) {
	if plan == nil || len(plan.jobs) == 0 {
		return runSetup{}, errors.New("a non-empty execution plan is required")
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
	setup := runSetup{limit: limit, plannedByID: plannedByID, approved: approved}
	for _, job := range plan.jobs {
		plannedByID[job.job.ID] = job
	}
	for _, id := range options.ApprovedManualJobs {
		job, exists := plannedByID[id]
		if !exists {
			setup.diagnostics = append(setup.diagnostics, errorDiagnostic("run.manual_job.missing", fmt.Sprintf("manual approval refers to unplanned job %q", id), id))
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
		backend, exists := e.backends[planned.backend]
		if !exists {
			return nil, fmt.Errorf("planned backend %q is no longer configured", planned.backend)
		}
		checkDiagnostics, err := backend.Check(ctx, cloneWorkflowJob(planned.job))
		if err != nil {
			return nil, fmt.Errorf("recheck backend %q for job %q: %w", planned.backend, planned.job.ID, err)
		}
		for _, item := range checkDiagnostics {
			if item.JobID == "" {
				item.JobID = planned.job.ID
			}
			diagnostics = append(diagnostics, item)
		}
	}
	return diagnostics, nil
}

func (e *engine) executePlan(ctx context.Context, plan *Plan, setup runSetup, runID string) (RunResult, error) {
	registry := &redactions{}
	limit := setup.limit
	plannedByID := setup.plannedByID
	approved := setup.approved
	result := RunResult{
		ID:           runID,
		WorkflowName: plan.Name(),
		Variables:    plan.Variables(),
		Outcome:      OutcomeSuccess,
		Diagnostics:  append([]workflow.Diagnostic(nil), setup.diagnostics...),
		Jobs:         make([]JobRunResult, len(plan.jobs)),
	}
	statuses := make(map[string]JobStatus, len(plan.jobs))
	resultIndex := make(map[string]int, len(plan.jobs))
	indegree := make(map[string]int, len(plan.jobs))
	dependents := make(map[string][]string, len(plan.jobs))
	ready := make([]string, 0, len(plan.jobs))
	for i, planned := range plan.jobs {
		statuses[planned.job.ID] = StatusPending
		resultIndex[planned.job.ID] = i
		result.Jobs[i] = JobRunResult{
			JobID:          planned.job.ID,
			Description:    planned.job.Description,
			Status:         StatusPending,
			AllowedFailure: planned.job.AllowFailure,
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
	var sequence uint64
	emit := func(event Event) error {
		if e.events == nil {
			return nil
		}
		sequence++
		event.Sequence = sequence
		event.RunID = runID
		if err := e.events.Emit(ctx, event); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
				return nil
			}
			return fmt.Errorf("emit %s event: %w", event.Type, err)
		}
		return nil
	}
	if err := emit(Event{Type: EventRunStarted}); err != nil {
		result.Outcome = OutcomeFailed
		return result, err
	}

	executions := make(chan executionResult, limit)
	running := 0
	terminalCount := 0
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
	finish := func(jobID string, status JobStatus, attempt, exitCode int) {
		statuses[jobID] = status
		result.Jobs[resultIndex[jobID]].Status = status
		terminalCount++
		recordError(emit(Event{
			Type:     EventJobFinished,
			JobID:    jobID,
			Attempt:  attempt,
			Status:   status,
			ExitCode: exitCode,
		}))
		for _, dependent := range dependents[jobID] {
			indegree[dependent]--
			if indegree[dependent] == 0 {
				ready = append(ready, dependent)
			}
		}
	}
	finishWithoutAttempt := func(jobID string, status JobStatus) {
		finish(jobID, status, 0, 0)
	}

	for {
		if runCtx.Err() != nil {
			for _, planned := range plan.jobs {
				if statuses[planned.job.ID] == StatusPending {
					finishWithoutAttempt(planned.job.ID, StatusCanceled)
				}
			}
		} else if !hasError() {
			for running < limit && len(ready) > 0 && runCtx.Err() == nil && !hasError() {
				id := ready[0]
				ready = ready[1:]
				if statuses[id] != StatusPending {
					continue
				}
				planned := plannedByID[id]
				if !dependenciesMatch(planned.job, statuses, plannedByID) {
					finishWithoutAttempt(id, StatusSkipped)
					continue
				}
				if planned.job.Manual {
					if _, isApproved := approved[id]; !isApproved {
						finishWithoutAttempt(id, StatusManual)
						continue
					}
				}

				attempt := len(result.Jobs[resultIndex[id]].Attempts) + 1
				secrets, err := e.resolveSecrets(runCtx, planned, registry)
				if err != nil {
					recordError(err)
					finishWithoutAttempt(id, StatusFailed)
					continue
				}
				output := JobOutput{}
				if e.output != nil {
					preparedOutput, err := e.output(runCtx, JobIdentity{RunID: runID, JobID: id, Attempt: attempt})
					if err != nil {
						recordError(fmt.Errorf("prepare output for job %q: %w", id, err))
						finishWithoutAttempt(id, StatusFailed)
						continue
					}
					output = preparedOutput
				}
				wrappedOutput, tracked := outputWriters(output, func(err error) {
					recordError(fmt.Errorf("write output for job %q: %w", id, err))
				})
				wrappedOutput, finalizeOutput := registry.wrap(wrappedOutput)
				if err := emit(Event{Type: EventJobStarted, JobID: id, Attempt: attempt, Status: StatusRunning}); err != nil {
					recordError(err)
					break
				}
				statuses[id] = StatusRunning
				result.Jobs[resultIndex[id]].Status = StatusRunning
				running++
				backend := e.backends[planned.backend]
				invocation := JobInvocation{Job: cloneWorkflowJob(planned.job), Attempt: attempt, Secrets: secrets}
				go func(jobID string, number int, backend Backend, invocation JobInvocation, output JobOutput, tracked runOutput, finalize func() error) {
					started := time.Now()
					jobResult, executeErr := backend.Execute(runCtx, invocation, output)
					outputErr := errors.Join(finalize(), tracked.stdout.Error(), tracked.stderr.Error())
					executions <- executionResult{
						jobID:     jobID,
						attempt:   number,
						result:    jobResult,
						err:       executeErr,
						outputErr: outputErr,
						duration:  time.Since(started),
					}
				}(id, attempt, backend, invocation, wrappedOutput, tracked, finalizeOutput)
			}
		}

		if running == 0 && terminalCount == len(plan.jobs) {
			break
		}
		if running == 0 && terminalCount < len(plan.jobs) && len(ready) == 0 {
			recordError(errors.New("execution plan cannot make progress"))
			for _, planned := range plan.jobs {
				if statuses[planned.job.ID] == StatusPending {
					finishWithoutAttempt(planned.job.ID, StatusCanceled)
				}
			}
			continue
		}

		if running > 0 {
			if runCtx.Err() != nil {
				execution := <-executions
				running--
				if !processExecution(execution, plannedByID, resultIndex, statuses, &result, emit, recordError, runCtx.Err() != nil, func() bool {
					return runCtx.Err() == nil && !hasError()
				}, finish) {
					ready = append(ready, execution.jobID)
				}
				continue
			}
			select {
			case execution := <-executions:
				running--
				if !processExecution(execution, plannedByID, resultIndex, statuses, &result, emit, recordError, false, func() bool {
					return runCtx.Err() == nil && !hasError()
				}, finish) {
					ready = append(ready, execution.jobID)
				}
			case <-runCtx.Done():
			}
		}
	}

	result.Outcome = outcomeFor(result.Jobs, ctx.Err() != nil, getError() != nil)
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
	canceled bool,
	canRetry func() bool,
	finish func(string, JobStatus, int, int),
) bool {
	index := resultIndex[execution.jobID]
	planned := plannedByID[execution.jobID]
	jobResult := &result.Jobs[index]
	identity := JobIdentity{RunID: result.ID, JobID: execution.jobID, Attempt: execution.attempt}
	jobResult.Attempts = append(jobResult.Attempts, AttemptResult{ID: identity.AttemptID(), Number: execution.attempt, ExitCode: execution.result.ExitCode, Duration: execution.duration})

	status := StatusSuccess
	switch {
	case execution.err != nil && !errors.Is(execution.err, context.Canceled) && !errors.Is(execution.err, context.DeadlineExceeded):
		status = StatusFailed
		recordError(fmt.Errorf("execute job %q: %w", execution.jobID, execution.err))
	case execution.outputErr != nil:
		status = StatusFailed
		recordError(fmt.Errorf("write output for job %q: %w", execution.jobID, execution.outputErr))
	case execution.err != nil && (errors.Is(execution.err, context.Canceled) || errors.Is(execution.err, context.DeadlineExceeded)):
		status = StatusCanceled
	case canceled:
		status = StatusCanceled
	case execution.result.ExitCode != 0:
		status = StatusFailed
	}

	if err := emit(Event{
		Type:     EventJobAttemptFinished,
		JobID:    execution.jobID,
		Attempt:  execution.attempt,
		Status:   status,
		ExitCode: execution.result.ExitCode,
		Duration: execution.duration,
	}); err != nil {
		recordError(err)
		status = StatusFailed
	}

	if status == StatusFailed && execution.err == nil && execution.outputErr == nil &&
		execution.result.ExitCode != 0 && execution.attempt <= planned.job.Retries && !canceled && canRetry() {
		statuses[execution.jobID] = StatusPending
		jobResult.Status = StatusPending
		return false
	}

	finish(execution.jobID, status, execution.attempt, execution.result.ExitCode)
	return true
}

func dependenciesMatch(job workflow.Job, statuses map[string]JobStatus, planned map[string]PlannedJob) bool {
	hasAnyOf := false
	anySatisfied := false
	for _, dependency := range job.Dependencies {
		upstream, exists := planned[dependency.JobID]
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
		satisfied := DependencySatisfied(dependency.Condition, status, upstream.job.AllowFailure)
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
		case StatusCanceled:
			return OutcomeCanceled
		}
	}
	if incomplete {
		return OutcomeIncomplete
	}
	return OutcomeSuccess
}

func newRunID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
