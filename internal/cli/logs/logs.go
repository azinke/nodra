// Package logs records redacted output and display-only resolved run snapshots.
package logs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/azinke/nodra/internal/termsafe"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/workflow"
)

const Retention = 30 * 24 * time.Hour

type Metadata struct {
	ArtifactScope string               `json:"artifact_scope,omitempty"`
	RunID         string               `json:"run_id"`
	RootRunID     string               `json:"root_run_id,omitempty"`
	RunPath       []string             `json:"run_path,omitempty"`
	Job           string               `json:"job"`
	Attempt       int                  `json:"attempt"`
	Status        engine.JobStatus     `json:"status"`
	ExitCode      int                  `json:"exit_code"`
	FailureKind   workflow.FailureKind `json:"failure_kind,omitempty"`
}

type RunRecordMetadata struct {
	Project              string `json:"project"`
	Scope                string `json:"scope"`
	Frontend             string `json:"frontend,omitempty"`
	WorkflowIdentity     string `json:"workflow_identity,omitempty"`
	ExecutionFingerprint string `json:"execution_fingerprint,omitempty"`
}

type Recorder struct {
	store         storage.Store
	events        engine.EventSink
	output        func(context.Context, engine.JobIdentity) (engine.JobOutput, error)
	mu            sync.Mutex
	jobs          map[string]*attempt
	runPaths      map[string][]string
	runScopes     map[string]string
	ready         func(engine.JobIdentity)
	plan          *engine.PlanSnapshot
	artifactScope string
	project       string
	workflow      string
	frontend      string
	workflowID    string
	fingerprint   string
	retryOf       string
	run           *engine.RunSnapshot
	record        storage.Record
}

type attempt struct {
	artifactScope string
	mu            sync.Mutex
	identity      engine.JobIdentity
	writer        storage.Writer
	created       time.Time
	rootRunID     string
	runPath       []string
	started       bool
	done          bool
}

type stream struct {
	attempt *attempt
	output  io.Writer
	persist *termsafe.Writer
}

func New(store storage.Store, events engine.EventSink, output func(context.Context, engine.JobIdentity) (engine.JobOutput, error), ready func(engine.JobIdentity)) *Recorder {
	return &Recorder{
		store: store, events: events, output: output, ready: ready,
		jobs: make(map[string]*attempt), runPaths: make(map[string][]string), runScopes: make(map[string]string),
	}
}

// SetPlan captures only display-safe fields. Call it before starting the run.
func (recorder *Recorder) SetPlan(plan *engine.Plan) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if plan == nil {
		recorder.plan = nil
		return
	}
	snapshot := engine.NewPlanSnapshot(plan)
	recorder.plan = &snapshot
}

// SetArtifactScope records the namespace used to look up each attempt's artifacts.
func (recorder *Recorder) SetArtifactScope(scope string) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	recorder.artifactScope = scope
}

// SetRunContext records the workspace and workflow marker for listing this run.
func (recorder *Recorder) SetRunContext(project, workflow string) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	recorder.project, recorder.workflow = project, workflow
}

// SetRetryContext records non-secret identity used to validate future retries.
func (recorder *Recorder) SetRetryContext(frontend, workflowIdentity, fingerprint, retryOf string) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	recorder.frontend, recorder.workflowID = frontend, workflowIdentity
	recorder.fingerprint, recorder.retryOf = fingerprint, retryOf
}

func (recorder *Recorder) startRun(id string) error {
	if recorder.plan == nil {
		return nil
	}
	if recorder.run != nil {
		// Nested runs have their own log identities but no independently supplied plan.
		return nil
	}
	snapshot := engine.RunSnapshot{
		Version: 1, ID: id, Project: recorder.project, Scope: recorder.artifactScope,
		Workflow: recorder.workflow, Frontend: recorder.frontend, WorkflowIdentity: recorder.workflowID,
		ExecutionFingerprint: recorder.fingerprint, RetryOf: recorder.retryOf, Plan: *recorder.plan,
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	metadata, err := json.Marshal(RunRecordMetadata{
		Project: recorder.project, Scope: recorder.artifactScope,
		Frontend: recorder.frontend, WorkflowIdentity: recorder.workflowID, ExecutionFingerprint: recorder.fingerprint,
	})
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	record, err := storage.Publish(recorder.store, storage.Record{
		Version: 1, Kind: "runs", ID: id, Created: now, Expires: now.Add(Retention), Metadata: metadata,
	}, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("persist run plan: %w", err)
	}
	recorder.run, recorder.record = &snapshot, record
	recorder.runPaths[id] = nil
	return nil
}

// SaveRun persists the terminal result after Run returns, including on failure
// or cancellation. Engine diagnostics may contain sensitive data, so only
// notices explicitly supplied by the caller are retained.
// Without SetPlan, recording remains log-only for compatibility.
func (recorder *Recorder) SaveRun(result engine.RunResult, notices ...workflow.Diagnostic) error {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.plan == nil {
		return nil
	}
	if recorder.run == nil {
		if result.ID == "" {
			// The engine rejected the run before allocating an ID or emitting events.
			return nil
		}
		return fmt.Errorf("run plan was not persisted")
	}
	if result.ID != recorder.run.ID {
		return fmt.Errorf("run result ID does not match persisted plan")
	}
	result = displayResult(result)
	result.Diagnostics = append([]workflow.Diagnostic(nil), notices...)
	snapshot := *recorder.run
	snapshot.Result = &result
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	record, err := recorder.store.Update(recorder.record, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("persist run result: %w", err)
	}
	recorder.run, recorder.record = &snapshot, record
	return nil
}

func displayResult(result engine.RunResult) engine.RunResult {
	result.Diagnostics = nil
	if result.Children != nil {
		result.Children = append([]engine.RunResult(nil), result.Children...)
		for i := range result.Children {
			result.Children[i] = displayResult(result.Children[i])
		}
	}
	return result
}

func (recorder *Recorder) Output(ctx context.Context, identity engine.JobIdentity) (engine.JobOutput, error) {
	writer, err := recorder.store.NewWriter()
	if err != nil {
		return engine.JobOutput{}, fmt.Errorf("create job log: %w", err)
	}
	output, err := recorder.output(ctx, identity)
	if err != nil {
		return engine.JobOutput{}, errors.Join(err, writer.Close())
	}
	job := &attempt{identity: identity, writer: writer, created: time.Now().UTC()}
	recorder.mu.Lock()
	job.artifactScope = recorder.artifactScope
	if scope := recorder.runScopes[identity.RunID]; scope != "" {
		job.artifactScope = scope
	}
	recorder.jobs[identity.AttemptID()] = job
	recorder.mu.Unlock()
	diagnostics := output.Diagnostics
	if diagnostics == nil {
		diagnostics = output.Stderr
	}
	if diagnostics == nil {
		diagnostics = io.Discard
	}
	preview := output.Preview
	if preview == nil {
		preview = output.Stderr
	}
	if preview == nil {
		preview = io.Discard
	}
	return engine.JobOutput{
		Stdout:      &stream{attempt: job, output: output.Stdout, persist: termsafe.NewWriter(writer)},
		Stderr:      &stream{attempt: job, output: output.Stderr, persist: termsafe.NewWriter(writer)},
		Diagnostics: &stream{attempt: job, output: diagnostics, persist: termsafe.NewWriter(writer)},
		Preview:     &stream{attempt: job, output: preview, persist: termsafe.NewWriter(writer)},
	}, nil
}

func (stream *stream) Write(data []byte) (int, error) {
	job := stream.attempt
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.done {
		return 0, fmt.Errorf("job log is closed")
	}
	if n, err := stream.persist.Write(data); err != nil || n != len(data) {
		if err == nil {
			err = io.ErrShortWrite
		}
		return n, fmt.Errorf("persist job output: %w", err)
	}
	return stream.output.Write(data)
}

func (recorder *Recorder) Emit(ctx context.Context, event engine.Event) error {
	identity := engine.JobIdentity{RunID: event.RunID, JobID: event.JobID, Attempt: event.Attempt}
	recorder.mu.Lock()
	if event.Type == engine.EventRunStarted {
		if recorder.runScopes == nil {
			recorder.runScopes = make(map[string]string)
		}
		recorder.runScopes[event.RunID] = event.ArtifactScope
		if event.ParentRunID == "" {
			if err := recorder.startRun(event.RunID); err != nil {
				recorder.mu.Unlock()
				return err
			}
		} else if parentPath, ok := recorder.runPaths[event.ParentRunID]; ok {
			path := append([]string(nil), parentPath...)
			recorder.runPaths[event.RunID] = append(path, event.ParentJobID)
			if event.Plan != nil && recorder.run != nil {
				if err := attachChildPlan(&recorder.run.Plan, recorder.runPaths[event.RunID], event.Plan); err != nil {
					recorder.mu.Unlock()
					return err
				}
				data, err := json.Marshal(recorder.run)
				if err == nil {
					recorder.record, err = recorder.store.Update(recorder.record, bytes.NewReader(data))
				}
				if err != nil {
					recorder.mu.Unlock()
					return fmt.Errorf("persist child plan: %w", err)
				}
			}
		}
	}
	job := recorder.jobs[identity.AttemptID()]
	rootRunID := ""
	if recorder.run != nil {
		rootRunID = recorder.run.ID
	}
	runPath := append([]string(nil), recorder.runPaths[identity.RunID]...)
	recorder.mu.Unlock()
	if job != nil {
		job.mu.Lock()
		switch event.Type {
		case engine.EventJobStarted:
			job.started = true
		case engine.EventJobAttemptFinished:
			if err := job.commit(event.Status, event.ExitCode, event.FailureKind, rootRunID, runPath); err != nil {
				job.mu.Unlock()
				return err
			}
			recorder.ready(job.identity)
		}
		job.mu.Unlock()
	}
	return recorder.events.Emit(ctx, event)
}

func (job *attempt) commit(status engine.JobStatus, exitCode int, failure workflow.FailureKind, rootRunID string, runPath []string) error {
	if job.done {
		return nil
	}
	details := Metadata{
		ArtifactScope: job.artifactScope,
		RunID:         job.identity.RunID, Job: job.identity.JobID,
		Attempt: job.identity.Attempt, Status: status, ExitCode: exitCode, FailureKind: failure,
	}
	if rootRunID != job.identity.RunID {
		details.RootRunID = rootRunID
	}
	if len(runPath) > 0 {
		details.RunPath = append([]string(nil), runPath...)
	}
	metadata, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = job.writer.Commit(storage.Record{
		Version: 1, Kind: "logs", ID: job.identity.AttemptID(),
		Created: job.created, Expires: time.Now().UTC().Add(Retention), Metadata: metadata,
	})
	job.done = true
	return errors.Join(err, job.writer.Close())
}

func (recorder *Recorder) Close() error {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	var result error
	for _, job := range recorder.jobs {
		job.mu.Lock()
		if !job.done {
			if job.started {
				rootRunID := ""
				if recorder.run != nil {
					rootRunID = recorder.run.ID
				}
				err := job.commit(engine.StatusCanceled, 0, workflow.FailureCanceled,
					rootRunID, recorder.runPaths[job.identity.RunID])
				result = errors.Join(result, err)
				if err == nil {
					recorder.ready(job.identity)
				}
			} else {
				job.done = true
				result = errors.Join(result, job.writer.Close())
			}
		}
		job.mu.Unlock()
	}
	return result
}
