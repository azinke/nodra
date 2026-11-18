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
	Job           string               `json:"job"`
	Attempt       int                  `json:"attempt"`
	Status        engine.JobStatus     `json:"status"`
	ExitCode      int                  `json:"exit_code"`
	FailureKind   workflow.FailureKind `json:"failure_kind,omitempty"`
}

type Recorder struct {
	store         storage.Store
	events        engine.EventSink
	output        func(context.Context, engine.JobIdentity) (engine.JobOutput, error)
	mu            sync.Mutex
	jobs          map[string]*attempt
	ready         func(engine.JobIdentity)
	plan          *engine.PlanSnapshot
	artifactScope string
	run           *engine.RunSnapshot
	record        storage.Record
}

type attempt struct {
	artifactScope string
	mu            sync.Mutex
	identity      engine.JobIdentity
	writer        storage.Writer
	created       time.Time
	started       bool
	done          bool
}

type stream struct {
	attempt *attempt
	output  io.Writer
	persist *termsafe.Writer
}

func New(store storage.Store, events engine.EventSink, output func(context.Context, engine.JobIdentity) (engine.JobOutput, error), ready func(engine.JobIdentity)) *Recorder {
	return &Recorder{store: store, events: events, output: output, ready: ready, jobs: make(map[string]*attempt)}
}

// SetPlan captures only display-safe fields. Call it before starting the run.
func (recorder *Recorder) SetPlan(plan *engine.Plan) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if plan == nil {
		recorder.plan = nil
		return
	}
	jobs := plan.Jobs()
	policies := plan.Policies()
	var policySnapshot *workflow.Policies
	if policies != (workflow.Policies{}) {
		policySnapshot = &policies
	}
	snapshot := engine.PlanSnapshot{
		Name: plan.Name(), Variables: plan.Variables(), Policies: policySnapshot, Jobs: make([]engine.JobSnapshot, 0, len(jobs)),
	}
	for _, planned := range jobs {
		job := planned.Job()
		snapshot.Jobs = append(snapshot.Jobs, engine.JobSnapshot{
			ID: job.ID, Description: job.Description, Group: job.Group, Dependencies: job.Dependencies,
			AllowFailure: job.AllowFailure, AllowFailureExitCodes: job.AllowFailureExitCodes,
			Manual: job.Manual, ManualConfirmation: job.ManualConfirmation, Retries: job.Retries,
			RetryPolicy: job.RetryPolicy, Delay: job.Delay, Interruptible: job.Interruptible,
			Backend: planned.Backend(), Image: job.Action.Image,
		})
	}
	recorder.plan = &snapshot
}

// SetArtifactScope records the namespace used to look up each attempt's artifacts.
func (recorder *Recorder) SetArtifactScope(scope string) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	recorder.artifactScope = scope
}

func (recorder *Recorder) startRun(id string) error {
	if recorder.plan == nil {
		return nil
	}
	if recorder.run != nil {
		// Nested runs have their own log identities but no independently supplied plan.
		return nil
	}
	snapshot := engine.RunSnapshot{Version: 1, ID: id, Plan: *recorder.plan}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	record, err := storage.Publish(recorder.store, storage.Record{
		Version: 1, Kind: "runs", ID: id, Created: now, Expires: now.Add(Retention),
	}, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("persist run plan: %w", err)
	}
	recorder.run, recorder.record = &snapshot, record
	return nil
}

// SaveRun persists the terminal result after Run returns, including on failure
// or cancellation. Diagnostics are not persisted because they may be sensitive.
// Without SetPlan, recording remains log-only for compatibility.
func (recorder *Recorder) SaveRun(result engine.RunResult) error {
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
	recorder.jobs[identity.AttemptID()] = job
	recorder.mu.Unlock()
	return engine.JobOutput{
		Stdout: &stream{attempt: job, output: output.Stdout, persist: termsafe.NewWriter(writer)},
		Stderr: &stream{attempt: job, output: output.Stderr, persist: termsafe.NewWriter(writer)},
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
		if err := recorder.startRun(event.RunID); err != nil {
			recorder.mu.Unlock()
			return err
		}
	}
	job := recorder.jobs[identity.AttemptID()]
	recorder.mu.Unlock()
	if job != nil {
		job.mu.Lock()
		switch event.Type {
		case engine.EventJobStarted:
			job.started = true
		case engine.EventJobAttemptFinished:
			if err := job.commit(event.Status, event.ExitCode, event.FailureKind); err != nil {
				job.mu.Unlock()
				return err
			}
			recorder.ready(job.identity)
		}
		job.mu.Unlock()
	}
	return recorder.events.Emit(ctx, event)
}

func (job *attempt) commit(status engine.JobStatus, exitCode int, failure workflow.FailureKind) error {
	if job.done {
		return nil
	}
	metadata, err := json.Marshal(Metadata{
		ArtifactScope: job.artifactScope,
		RunID:         job.identity.RunID, Job: job.identity.JobID,
		Attempt: job.identity.Attempt, Status: status, ExitCode: exitCode, FailureKind: failure,
	})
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
				err := job.commit(engine.StatusCanceled, 0, workflow.FailureCanceled)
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
