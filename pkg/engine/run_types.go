package engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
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
	digest := identity.digest()
	return hex.EncodeToString(digest[:])
}

// NumericID identifies the attempt like AttemptID, as a positive decimal number
// that a 53-bit floating-point integer represents exactly.
func (identity JobIdentity) NumericID() string {
	digest := identity.digest()
	return strconv.FormatUint(max(binary.BigEndian.Uint64(digest[:])>>11, 1), 10)
}

func (identity JobIdentity) digest() [sha256.Size]byte {
	return sha256.Sum256([]byte(identity.RunID + "\x00" + identity.JobID + "\x00" + strconv.Itoa(identity.Attempt)))
}

type JobOutput struct {
	Stdout io.Writer
	Stderr io.Writer
	// Preview receives command previews, redacted and excluded from coverage.
	// Nil defaults to Stderr when the engine prepares output writers.
	Preview io.Writer
	// Diagnostics is retained and redacted like stderr, but does not feed
	// command-output interpretation such as coverage extraction. Nil defaults
	// to Stderr when the engine prepares output writers.
	Diagnostics io.Writer
}

type JobInvocation struct {
	// DeferDiagnostics schedules a bounded in-memory diagnostic flush after
	// attempt classification and artifact publication, before output closes.
	// Backends must enqueue before Execute returns and must not enqueue daemon
	// work or retain the attempt workspace through this callback. Nil means
	// direct callers receive diagnostics synchronously.
	DeferDiagnostics func(func())
	Job              workflow.Job
	Attempt          int
	// Identity names the attempt within its run.
	Identity JobIdentity
	// Workspace is the attempt-owned workspace root. It is empty when the
	// engine has no WorkspaceProvider, and backends then use their own
	// configured workspace.
	Workspace string
	// ContainerWorkspace reports whether any command in this attempt uses a
	// container workspace, including source and build hooks.
	ContainerWorkspace bool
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
	pipelineStatus     JobStatus
	Tests              *TestSummary
	childOutcome       RunOutcome
	childBlockedReason string
	ExitCode           int
	FailureKind        workflow.FailureKind
}

type RunOptions struct {
	root            *rootExecution
	parentRunID     string
	parentJobID     string
	depth           int
	childApprovals  map[string][]string
	executionDigest string
	// upstream snapshots the ancestor runs' job states for artifact restore.
	upstream upstreamRuns
	// RunID pre-assigns the run identity, for example so that a frontend can
	// expose it to jobs while loading. It must satisfy workflow.ValidRunID and
	// be unique among runs; empty generates a fresh identity.
	RunID              string
	ApprovedManualJobs []string
	// ManualApprovals keeps eligible manual jobs available for approval.
	// Blocking jobs wait until approved or the channel closes. Optional jobs
	// remain available while other work is active. Requests are run-scoped.
	ManualApprovals <-chan string
	Retry           *RetryState
	Concurrency     int
	Coordinator     *Coordinator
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
	// Children is keyed by the parent trigger job ID.
	Children map[string]*RetryState
	// ExecutionDigest validates the compiled child plan before reusing results.
	ExecutionDigest string
}

// RetryJob is the retained state of one job in the source run.
type RetryJob struct {
	// Focused environment stops retain allowed failures and unplayed optional jobs.
	keepTerminal       bool
	Tests              *TestSummary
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
	EventJobWaiting         EventType = "job_waiting"
	EventJobApproved        EventType = "job_approved"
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
	Tests       *TestSummary         `json:"tests,omitempty"`
	ID          string               `json:"id,omitempty"`
	Number      int                  `json:"number"`
	ExitCode    int                  `json:"exit_code"`
	Duration    time.Duration        `json:"duration_ns,omitempty"`
	FailureKind workflow.FailureKind `json:"failure_kind,omitempty"`
}

type JobRunResult struct {
	Tests              *TestSummary          `json:"tests,omitempty"`
	Runner             string                `json:"runner,omitempty"`
	Coverage           *float64              `json:"coverage,omitempty"`
	Environment        *workflow.Environment `json:"environment,omitempty"`
	JobID              string                `json:"job_id"`
	Description        string                `json:"description,omitempty"`
	BlockedReason      string                `json:"blocked_reason,omitempty"`
	SkipReason         string                `json:"skip_reason,omitempty"`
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
	Simulated       bool                          `json:"simulated,omitempty"`
	LiveApprovals   []string                      `json:"live_approvals,omitempty"`
	ParentRunID     string                        `json:"parent_run_id,omitempty"`
	ParentJobID     string                        `json:"parent_job_id,omitempty"`
	Children        []RunResult                   `json:"children,omitempty"`
	ID              string                        `json:"id"`
	WorkflowName    string                        `json:"workflow_name,omitempty"`
	ExecutionDigest string                        `json:"execution_digest,omitempty"`
	Variables       []workflow.VariableDefinition `json:"variables,omitempty"`
	Policies        *workflow.Policies            `json:"policies,omitempty"`
	Outcome         RunOutcome                    `json:"outcome"`
	Jobs            []JobRunResult                `json:"jobs"`
	Diagnostics     []workflow.Diagnostic         `json:"diagnostics,omitempty"`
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
	stdout      *trackingWriter
	stderr      *trackingWriter
	diagnostics *trackingWriter
	preview     *trackingWriter
}

func (output runOutput) Error() error {
	var diagnosticErr, previewErr error
	if output.diagnostics != nil && output.diagnostics != output.stderr {
		diagnosticErr = output.diagnostics.Error()
	}
	if output.preview != nil && output.preview != output.stderr {
		previewErr = output.preview.Error()
	}
	return errors.Join(output.stdout.Error(), output.stderr.Error(), diagnosticErr, previewErr)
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
	tracked.diagnostics = tracked.stderr
	if output.Diagnostics != nil {
		tracked.diagnostics = &trackingWriter{writer: output.Diagnostics, onError: onError}
	}
	tracked.preview = tracked.stderr
	if output.Preview != nil {
		tracked.preview = &trackingWriter{writer: output.Preview, onError: onError}
	}
	return JobOutput{Stdout: tracked.stdout, Stderr: tracked.stderr, Diagnostics: tracked.diagnostics, Preview: tracked.preview}, tracked
}
