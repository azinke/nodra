package ui

import (
	"encoding/json"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

type runEvent struct {
	Version        int                  `json:"version"`
	Type           engine.EventType     `json:"type"`
	Sequence       uint64               `json:"sequence"`
	RunID          string               `json:"run_id"`
	ParentRunID    string               `json:"parent_run_id,omitempty"`
	ParentJobID    string               `json:"parent_job_id,omitempty"`
	JobID          string               `json:"job_id,omitempty"`
	Attempt        int                  `json:"attempt,omitempty"`
	Status         engine.JobStatus     `json:"status,omitempty"`
	ExitCode       *int                 `json:"exit_code,omitempty"`
	Outcome        engine.RunOutcome    `json:"outcome,omitempty"`
	Duration       time.Duration        `json:"duration_ns,omitempty"`
	FailureKind    workflow.FailureKind `json:"failure_kind,omitempty"`
	AllowedFailure bool                 `json:"allowed_failure,omitempty"`
	ReusedFrom     string               `json:"reused_from,omitempty"`
}

func (reporter *Reporter) writeRunEvent(event engine.Event) error {
	line := runEvent{
		Version: 1, Type: event.Type, Sequence: event.Sequence, RunID: event.RunID,
		ParentRunID: event.ParentRunID, ParentJobID: event.ParentJobID,
		JobID: event.JobID, Attempt: event.Attempt, Status: event.Status,
		Outcome: event.Outcome, Duration: event.Duration, FailureKind: event.FailureKind,
		AllowedFailure: event.AllowedFailure, ReusedFrom: event.ReusedFrom,
	}
	if event.Type == engine.EventJobAttemptFinished {
		line.ExitCode = &event.ExitCode
	}
	err := reporter.writeJSON(line)
	reporter.recordError(err)
	return err
}

func (reporter *Reporter) resultDocument(outcome Outcome) any {
	if reporter.format == "jsonl" {
		return struct {
			Type string `json:"type"`
			Outcome
		}{Type: "result", Outcome: outcome}
	}
	return outcome
}

func (reporter *Reporter) writeJSON(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeFull(reporter.options.Stdout, append(data, '\n'))
}
