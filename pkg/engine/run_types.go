package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

type JobIdentity struct {
	RunID   string
	JobID   string
	Attempt int
}

// AttemptID identifies one execution attempt, independently of its output digest.
func (identity JobIdentity) AttemptID() string {
	digest := sha256.Sum256([]byte(identity.RunID + "\x00" + identity.JobID + "\x00" + strconv.Itoa(identity.Attempt)))
	return hex.EncodeToString(digest[:])
}

type JobOutput struct {
	Stdout io.Writer
	Stderr io.Writer
}

type JobInvocation struct {
	Job     workflow.Job
	Attempt int
	// Identity names the attempt within its run.
	Identity JobIdentity
	// Workspace is the attempt-owned workspace root. It is empty when the
	// engine has no WorkspaceProvider, and backends then use their own
	// configured workspace.
	Workspace string
	// RecordContainerRuntime records a runtime before it starts containers so
	// abandoned workspaces can later be cleaned by the same runtime.
	RecordContainerRuntime func(ContainerRuntime) error
	// Secrets contains only approved non-file environment bindings for this
	// attempt. File-backed bindings are excluded and provided through
	// SecretFilePaths.
	Secrets map[string]secret.Value
	// SecretFilePaths maps approved file-backed secret destinations to
	// temporary host paths owned by the engine for this attempt. They remain
	// valid across backend Execute calls and are removed after backend cleanup.
	SecretFilePaths map[string]string
}

type JobResult struct {
	childOutcome       RunOutcome
	childBlockedReason string
	ExitCode           int
	FailureKind        workflow.FailureKind
}

type RunOptions struct {
	root        *rootExecution
	parentRunID string
	parentJobID string
	depth       int
	// upstream snapshots the ancestor runs' job states for artifact restore.
	upstream upstreamRuns
	// RunID pre-assigns the run identity, for example so that a frontend can
	// expose it to jobs while loading. It must satisfy workflow.ValidRunID and
	// be unique among runs; empty generates a fresh identity.
	RunID              string
	ApprovedManualJobs []string
	Retry              *RetryState
	Concurrency        int
	Coordinator        *Coordinator
	// CoordinationScope separates resource and supersession namespaces.
	// Reuse a coordinator for in-process coordination. An external coordinator
	// uses a trusted project scope to coordinate separate instances/processes.
	CoordinationScope    string
	Supersession         SupersessionContext
	SuppressSupersession bool
	Clock                Clock
}

// RetryState seeds a new run with validated terminal results from an earlier
// run. Successful jobs are reused; failed and manual jobs are executed again.
type RetryState struct {
	SourceRunID string
	Jobs        []RetryJob
}

// RetryJob is the retained state of one job in the source run.
type RetryJob struct {
	JobID              string
	Status             JobStatus
	AllowedFailure     bool
	BlockedReason      string
	Attempt            int
	ArtifactsPublished bool
	ArtifactRunID      string
}

type SupersessionContext struct {
	Ref    string
	Commit string
	// NewCommit enables notification of older runs on the same ref, but only
	// when their actual commit differs. Run IDs are not commit identities.
	NewCommit bool
}

type Clock interface {
	Now() time.Time
	NewTimer(time.Duration) Timer
}

type Timer interface {
	C() <-chan time.Time
	Stop() bool
	Reset(time.Duration) bool
}

type EventType string

const (
	EventRunStarted         EventType = "run_started"
	EventJobStarted         EventType = "job_started"
	EventJobAttemptFinished EventType = "job_attempt_finished"
	EventJobFinished        EventType = "job_finished"
	EventRunFinished        EventType = "run_finished"
	// EventWarning reports a non-fatal problem, such as a cache or workspace
	// cleanup failure, in Message.
	EventWarning EventType = "warning"
)

type Event struct {
	Plan               *PlanSnapshot
	ArtifactScope      string
	ParentRunID        string
	ParentJobID        string
	Sequence           uint64
	RunID              string
	Type               EventType
	JobID              string
	Attempt            int
	Status             JobStatus
	ExitCode           int
	Outcome            RunOutcome
	Duration           time.Duration
	FailureKind        workflow.FailureKind
	AllowedFailure     bool
	ManualConfirmation string
	ReusedFrom         string
	Message            string
}

type AttemptResult struct {
	ID          string               `json:"id,omitempty"`
	Number      int                  `json:"number"`
	ExitCode    int                  `json:"exit_code"`
	Duration    time.Duration        `json:"duration_ns,omitempty"`
	FailureKind workflow.FailureKind `json:"failure_kind,omitempty"`
}

type JobRunResult struct {
	Runner             string                `json:"runner,omitempty"`
	Coverage           *float64              `json:"coverage,omitempty"`
	Environment        *workflow.Environment `json:"environment,omitempty"`
	JobID              string                `json:"job_id"`
	Description        string                `json:"description,omitempty"`
	BlockedReason      string                `json:"blocked_reason,omitempty"`
	ManualConfirmation string                `json:"manual_confirmation,omitempty"`
	Status             JobStatus             `json:"status"`
	AllowedFailure     bool                  `json:"allowed_failure"`
	ReusedFrom         string                `json:"reused_from,omitempty"`
	ArtifactsPublished bool                  `json:"artifacts_published,omitempty"`
	ArtifactRunID      string                `json:"artifact_run_id,omitempty"`
	ArtifactAttempt    int                   `json:"artifact_attempt,omitempty"`
	Attempts           []AttemptResult       `json:"attempts"`
}

type RunResult struct {
	ParentRunID  string                        `json:"parent_run_id,omitempty"`
	ParentJobID  string                        `json:"parent_job_id,omitempty"`
	Children     []RunResult                   `json:"children,omitempty"`
	ID           string                        `json:"id"`
	WorkflowName string                        `json:"workflow_name,omitempty"`
	Variables    []workflow.VariableDefinition `json:"variables,omitempty"`
	Policies     *workflow.Policies            `json:"policies,omitempty"`
	Outcome      RunOutcome                    `json:"outcome"`
	Jobs         []JobRunResult                `json:"jobs"`
	Diagnostics  []workflow.Diagnostic         `json:"diagnostics,omitempty"`
}

type executionResult struct {
	runner    string
	coverage  *float64
	children  []RunResult
	jobID     string
	attempt   int
	result    JobResult
	err       error
	outputErr error
	duration  time.Duration
	slot      *slotReservation
	lease     *ResourceLease
	canceled  bool
	// published reports that the attempt stored its artifacts.
	published bool
	warnings  []string
}

type resourceGrant struct {
	jobID        string
	slot         *slotReservation
	lease        *ResourceLease
	waitCanceled context.CancelFunc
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
