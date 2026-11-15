package engine

import (
	"io"
	"sync"

	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

type JobIdentity struct {
	RunID   string
	JobID   string
	Attempt int
}

type JobOutput struct {
	Stdout io.Writer
	Stderr io.Writer
}

type JobInvocation struct {
	Job     workflow.Job
	Attempt int
	// Secrets contains only approved environment bindings for this attempt.
	Secrets map[string]secret.Value
}

type JobResult struct {
	ExitCode int
}

type RunOptions struct {
	ApprovedManualJobs []string
	Concurrency        int
}

type EventType string

const (
	EventRunStarted         EventType = "run_started"
	EventJobStarted         EventType = "job_started"
	EventJobAttemptFinished EventType = "job_attempt_finished"
	EventJobFinished        EventType = "job_finished"
	EventRunFinished        EventType = "run_finished"
)

type Event struct {
	Sequence uint64
	RunID    string
	Type     EventType
	JobID    string
	Attempt  int
	Status   JobStatus
	ExitCode int
	Outcome  RunOutcome
}

type AttemptResult struct {
	Number   int `json:"number"`
	ExitCode int `json:"exit_code"`
}

type JobRunResult struct {
	JobID          string          `json:"job_id"`
	Status         JobStatus       `json:"status"`
	AllowedFailure bool            `json:"allowed_failure"`
	Attempts       []AttemptResult `json:"attempts"`
}

type RunResult struct {
	ID          string                `json:"id"`
	Outcome     RunOutcome            `json:"outcome"`
	Jobs        []JobRunResult        `json:"jobs"`
	Diagnostics []workflow.Diagnostic `json:"diagnostics,omitempty"`
}

type executionResult struct {
	jobID     string
	attempt   int
	result    JobResult
	err       error
	outputErr error
}

type runOutput struct {
	stdout *trackingWriter
	stderr *trackingWriter
}

type trackingWriter struct {
	mu      sync.Mutex
	writer  io.Writer
	err     error
	onError func(error)
}

func (writer *trackingWriter) Write(data []byte) (int, error) {
	writer.mu.Lock()
	if writer.err != nil {
		err := writer.err
		writer.mu.Unlock()
		return 0, err
	}
	n, err := writer.writer.Write(data)
	var notify error
	if err != nil {
		writer.err = err
	} else if n != len(data) {
		writer.err = io.ErrShortWrite
	}
	if writer.err != nil {
		notify = writer.err
	}
	resultErr := writer.err
	writer.mu.Unlock()
	if notify != nil && writer.onError != nil {
		writer.onError(notify)
	}
	return n, resultErr
}

func (writer *trackingWriter) Error() error {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.err
}

func outputWriters(output JobOutput, onError func(error)) (JobOutput, runOutput) {
	stdout := output.Stdout
	if stdout == nil {
		stdout = io.Discard
	}
	stderr := output.Stderr
	if stderr == nil {
		stderr = io.Discard
	}
	tracked := runOutput{
		stdout: &trackingWriter{writer: stdout, onError: onError},
		stderr: &trackingWriter{writer: stderr, onError: onError},
	}
	return JobOutput{Stdout: tracked.stdout, Stderr: tracked.stderr}, tracked
}
