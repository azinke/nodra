package workflow

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/secret"
)

type Condition string

const (
	OnSuccess Condition = "success"
	OnFailure Condition = "failure"
	Always    Condition = "always"
)

type FailureKind string

const (
	FailureScript         FailureKind = "script_failure"
	FailureJobTimeout     FailureKind = "job_execution_timeout"
	FailureUnknown        FailureKind = "unknown_failure"
	FailureRunnerSystem   FailureKind = "runner_system_failure"
	FailureInfrastructure FailureKind = "infrastructure_failure"
	FailureOutput         FailureKind = "output_failure"
	FailureCanceled       FailureKind = "canceled"
)

type RetryPolicy struct {
	When      []FailureKind `json:"when,omitempty"`
	ExitCodes []int         `json:"exit_codes,omitempty"`
}

type NewCommitPolicy string

const (
	AutoCancelConservative  NewCommitPolicy = "conservative"
	AutoCancelInterruptible NewCommitPolicy = "interruptible"
	AutoCancelNone          NewCommitPolicy = "none"
)

type JobFailurePolicy string

const (
	AutoCancelOnJobFailureAll  JobFailurePolicy = "all"
	AutoCancelOnJobFailureNone JobFailurePolicy = "none"
)

type AutoCancelPolicy struct {
	OnNewCommit  NewCommitPolicy  `json:"on_new_commit,omitempty"`
	OnJobFailure JobFailurePolicy `json:"on_job_failure,omitempty"`
}

type Policies struct {
	AutoCancel AutoCancelPolicy `json:"auto_cancel,omitempty"`
}

type Dependency struct {
	JobID     string    `json:"job"`
	Condition Condition `json:"condition"`
	Optional  bool      `json:"optional,omitempty"`
	// AnyOf groups all AnyOf dependencies on a job into one OR condition.
	AnyOf bool `json:"any_of,omitempty"`
}

type Command struct {
	Path    string            `json:"path"`
	Args    []string          `json:"args,omitempty"`
	Dir     string            `json:"dir,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Timeout time.Duration     `json:"timeout_ns,omitempty"`
	Image   string            `json:"image,omitempty"`
}

type Group struct {
	Name  string `json:"name"`
	Order int    `json:"order"`
}

// ArtifactSpec keeps artifact selection separate from ordering dependencies.
// Paths are exact relative file names, not patterns or directories.
type ArtifactSpec struct {
	Paths     []string      `json:"paths,omitempty"`
	When      artifact.When `json:"when,omitempty"`
	Producers []string      `json:"producers,omitempty"`
}

type Job struct {
	ID                    string        `json:"id"`
	Description           string        `json:"description,omitempty"`
	Action                Command       `json:"command"`
	Group                 *Group        `json:"group,omitempty"`
	Dependencies          []Dependency  `json:"dependencies,omitempty"`
	AllowFailure          bool          `json:"allow_failure,omitempty"`
	AllowFailureExitCodes []int         `json:"allow_failure_exit_codes,omitempty"`
	Manual                bool          `json:"manual,omitempty"`
	Retries               int           `json:"retries,omitempty"`
	RetryPolicy           *RetryPolicy  `json:"retry_policy,omitempty"`
	Delay                 time.Duration `json:"delay_ns,omitempty"`
	ManualConfirmation    string        `json:"manual_confirmation,omitempty"`
	ResourceGroup         string        `json:"resource_group,omitempty"`
	Interruptible         bool          `json:"interruptible,omitempty"`
	// Secrets maps logical binding names to destination environment variable names.
	Secrets   map[string]string `json:"secrets,omitempty"`
	Artifacts *ArtifactSpec     `json:"artifacts,omitempty"`
}

// VariableDefinition contains public workflow metadata, never a variable value.
type VariableDefinition struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Options     []string `json:"options,omitempty"`
	Expand      *bool    `json:"expand,omitempty"`
}

type Workflow struct {
	name      string
	jobs      []Job
	byID      map[string]int
	variables []VariableDefinition
	policies  Policies
}

// New validates jobs and returns an immutable workflow snapshot.
func New(jobs []Job) (Workflow, error) {
	return NewWithMetadata(jobs, "", nil)
}

// NewWithName validates jobs and associates a provider-neutral workflow name.
func NewWithName(jobs []Job, name string) (Workflow, error) {
	return NewWithMetadata(jobs, name, nil)
}

// NewWithMetadata validates and snapshots jobs and public variable definitions.
func NewWithMetadata(jobs []Job, name string, variables []VariableDefinition) (Workflow, error) {
	return NewWithPolicies(jobs, name, variables, Policies{})
}

// NewWithPolicies validates and snapshots a workflow and its provider-neutral policies.
func NewWithPolicies(jobs []Job, name string, variables []VariableDefinition, policies Policies) (Workflow, error) {
	copyOfJobs := cloneJobs(jobs)
	diagnostics := validateJobs(copyOfJobs)
	diagnostics = append(diagnostics, validatePolicies(policies)...)
	if len(diagnostics) > 0 {
		return Workflow{}, newValidationError(diagnostics)
	}

	byID := make(map[string]int, len(copyOfJobs))
	for i, job := range copyOfJobs {
		byID[job.ID] = i
	}
	return Workflow{name: name, jobs: copyOfJobs, byID: byID, variables: cloneVariableDefinitions(variables), policies: policies}, nil
}

func (w Workflow) Name() string {
	return w.name
}

func (w Workflow) Variables() []VariableDefinition {
	return cloneVariableDefinitions(w.variables)
}

func (w Workflow) Policies() Policies {
	return w.policies
}

func (w Workflow) Jobs() []Job {
	return cloneJobs(w.jobs)
}

func (w Workflow) Job(id string) (Job, bool) {
	index, ok := w.byID[id]
	if !ok {
		return Job{}, false
	}
	return cloneJob(w.jobs[index]), true
}

func (w Workflow) Len() int {
	return len(w.jobs)
}

func (w Workflow) Validate() []Diagnostic {
	diagnostics := validateJobs(cloneJobs(w.jobs))
	return append(diagnostics, validatePolicies(w.policies)...)
}

func validateJobs(jobs []Job) []Diagnostic {
	var diagnostics []Diagnostic
	byID := make(map[string]Job, len(jobs))
	for _, job := range jobs {
		if strings.TrimSpace(job.ID) == "" {
			diagnostics = append(diagnostics, diagnostic("workflow.job_id.empty", "job ID must not be empty", ""))
			continue
		}
		if _, exists := byID[job.ID]; exists {
			diagnostics = append(diagnostics, diagnostic("workflow.job_id.duplicate", fmt.Sprintf("duplicate job ID %q", job.ID), job.ID))
			continue
		}
		byID[job.ID] = job
		if strings.TrimSpace(job.Action.Path) == "" {
			diagnostics = append(diagnostics, diagnostic("workflow.command.path.empty", "command path must not be empty", job.ID))
		}
		if job.Retries < 0 {
			diagnostics = append(diagnostics, diagnostic("workflow.retries.negative", "retry count must not be negative", job.ID))
		}
		if job.Delay < 0 {
			diagnostics = append(diagnostics, diagnostic("workflow.delay.negative", "job delay must not be negative", job.ID))
		}
		if job.Delay > 0 && job.Manual {
			diagnostics = append(diagnostics, diagnostic("workflow.delay.manual", "a job cannot be both delayed and manual", job.ID))
		}
		if job.ManualConfirmation != "" {
			if !job.Manual {
				diagnostics = append(diagnostics, diagnostic("workflow.manual_confirmation.job", "manual confirmation requires a manual job", job.ID))
			}
			if strings.TrimSpace(job.ManualConfirmation) == "" {
				diagnostics = append(diagnostics, diagnostic("workflow.manual_confirmation.invalid", "manual confirmation must not be empty", job.ID))
			}
		}
		if job.ResourceGroup != "" && (strings.TrimSpace(job.ResourceGroup) == "" || len(job.ResourceGroup) > 255 || strings.IndexByte(job.ResourceGroup, 0) >= 0) {
			diagnostics = append(diagnostics, diagnostic("workflow.resource_group.invalid", "resource group must be NUL-free and at most 255 bytes", job.ID))
		}
		seenAllowedCodes := make(map[int]struct{}, len(job.AllowFailureExitCodes))
		if job.AllowFailure && len(job.AllowFailureExitCodes) > 0 {
			diagnostics = append(diagnostics, diagnostic("workflow.allow_failure.conflict", "boolean allow_failure cannot be combined with exit-code allow_failure", job.ID))
		}
		for _, code := range job.AllowFailureExitCodes {
			if _, duplicate := seenAllowedCodes[code]; duplicate {
				diagnostics = append(diagnostics, diagnostic("workflow.allow_failure.exit_codes.duplicate", "allowed failure exit codes must be unique", job.ID))
			}
			seenAllowedCodes[code] = struct{}{}
		}
		if job.RetryPolicy != nil {
			diagnostics = append(diagnostics, validateRetryPolicy(job.ID, *job.RetryPolicy)...)
		}
		if job.Artifacts != nil {
			spec := job.Artifacts
			if len(spec.Paths) != 0 {
				if _, err := artifact.NewOutput(spec.Paths, spec.When); err != nil {
					diagnostics = append(diagnostics, diagnostic("workflow.artifact.output", err.Error(), job.ID))
				}
			} else if spec.When != "" {
				diagnostics = append(diagnostics, diagnostic("workflow.artifact.output", "artifact condition requires output paths", job.ID))
			}
			if _, err := artifact.NewInput(spec.Producers); err != nil {
				diagnostics = append(diagnostics, diagnostic("workflow.artifact.input", err.Error(), job.ID))
			}
		}
		if job.Action.Timeout < 0 {
			diagnostics = append(diagnostics, diagnostic("workflow.timeout.negative", "command timeout must not be negative", job.ID))
		}
		destinations := make(map[string]bool)
		for binding, destination := range job.Secrets {
			if err := (secret.Ref{Scope: "default", Name: binding}).Validate(); err != nil {
				diagnostics = append(diagnostics, diagnostic("workflow.secret.binding", "invalid secret binding name", job.ID))
			}
			key := strings.ToUpper(destination)
			if !secret.ValidEnvName(destination) || destinations[key] {
				diagnostics = append(diagnostics, diagnostic("workflow.secret.environment", "secret destinations must be valid, distinct environment names", job.ID))
			}
			destinations[key] = true
			for name := range job.Action.Env {
				if strings.EqualFold(name, destination) {
					diagnostics = append(diagnostics, diagnostic("workflow.secret.conflict", "secret destination conflicts with command environment", job.ID))
				}
			}
		}
	}

	for _, job := range jobs {
		seenDependencies := make(map[string]struct{}, len(job.Dependencies))
		for _, dependency := range job.Dependencies {
			if _, duplicate := seenDependencies[dependency.JobID]; duplicate {
				diagnostics = append(diagnostics, diagnostic("workflow.dependency.duplicate", fmt.Sprintf("job %q has duplicate dependency %q", job.ID, dependency.JobID), job.ID))
				continue
			}
			seenDependencies[dependency.JobID] = struct{}{}
			if dependency.JobID == job.ID {
				diagnostics = append(diagnostics, diagnostic("workflow.dependency.self", "job cannot depend on itself", job.ID))
				continue
			}
			if _, exists := byID[dependency.JobID]; !exists && !dependency.Optional {
				diagnostics = append(diagnostics, diagnostic("workflow.dependency.missing", fmt.Sprintf("dependency %q does not exist", dependency.JobID), job.ID))
			}
			if !validCondition(dependency.Condition) {
				diagnostics = append(diagnostics, diagnostic("workflow.dependency.condition", fmt.Sprintf("unknown dependency condition %q", dependency.Condition), job.ID))
			}
		}
		if job.Artifacts != nil {
			for _, producer := range job.Artifacts.Producers {
				source, exists := byID[producer]
				if !exists || source.Artifacts == nil || len(source.Artifacts.Paths) == 0 {
					diagnostics = append(diagnostics, diagnostic("workflow.artifact.producer", fmt.Sprintf("artifact producer %q has no output", producer), job.ID))
					continue
				}
				ordered := false
				for _, dependency := range job.Dependencies {
					if dependency.JobID == producer && !dependency.Optional && !dependency.AnyOf {
						ordered = true
						break
					}
				}
				if !ordered {
					diagnostics = append(diagnostics, diagnostic("workflow.artifact.order", fmt.Sprintf("artifact producer %q requires a mandatory ordering dependency", producer), job.ID))
				}
			}
		}
	}

	if hasErrors(diagnostics) {
		return diagnostics
	}
	diagnostics = append(diagnostics, cycleDiagnostics(jobs, byID)...)
	return diagnostics
}

func validatePolicies(policies Policies) []Diagnostic {
	var diagnostics []Diagnostic
	if policies.AutoCancel.OnNewCommit != "" && policies.AutoCancel.OnNewCommit != AutoCancelConservative &&
		policies.AutoCancel.OnNewCommit != AutoCancelInterruptible && policies.AutoCancel.OnNewCommit != AutoCancelNone {
		diagnostics = append(diagnostics, diagnostic("workflow.auto_cancel.on_new_commit", "unknown newer-run cancellation policy", ""))
	}
	if policies.AutoCancel.OnJobFailure != "" && policies.AutoCancel.OnJobFailure != AutoCancelOnJobFailureAll &&
		policies.AutoCancel.OnJobFailure != AutoCancelOnJobFailureNone {
		diagnostics = append(diagnostics, diagnostic("workflow.auto_cancel.on_job_failure", "unknown job-failure cancellation policy", ""))
	}
	return diagnostics
}

func validateRetryPolicy(jobID string, policy RetryPolicy) []Diagnostic {
	var diagnostics []Diagnostic
	seenKinds := make(map[FailureKind]struct{}, len(policy.When))
	for _, kind := range policy.When {
		if kind != FailureScript && kind != FailureJobTimeout && kind != FailureUnknown && kind != FailureRunnerSystem {
			diagnostics = append(diagnostics, diagnostic("workflow.retry.when", fmt.Sprintf("unknown retry failure kind %q", kind), jobID))
		}
		if _, duplicate := seenKinds[kind]; duplicate {
			diagnostics = append(diagnostics, diagnostic("workflow.retry.when.duplicate", "retry failure kinds must be unique", jobID))
		}
		seenKinds[kind] = struct{}{}
	}
	seenCodes := make(map[int]struct{}, len(policy.ExitCodes))
	for _, code := range policy.ExitCodes {
		if _, duplicate := seenCodes[code]; duplicate {
			diagnostics = append(diagnostics, diagnostic("workflow.retry.exit_codes.duplicate", "retry exit codes must be unique", jobID))
		}
		seenCodes[code] = struct{}{}
	}
	if len(policy.When) == 0 && len(policy.ExitCodes) == 0 {
		diagnostics = append(diagnostics, diagnostic("workflow.retry.selector.empty", "retry policy requires a failure kind or exit code", jobID))
	}
	return diagnostics
}

func cycleDiagnostics(jobs []Job, byID map[string]Job) []Diagnostic {
	indegree := make(map[string]int, len(jobs))
	dependents := make(map[string][]string, len(jobs))
	ready := make([]string, 0, len(jobs))
	for _, job := range jobs {
		for _, dependency := range job.Dependencies {
			if _, exists := byID[dependency.JobID]; !exists {
				continue
			}
			indegree[job.ID]++
			dependents[dependency.JobID] = append(dependents[dependency.JobID], job.ID)
		}
		if indegree[job.ID] == 0 {
			ready = append(ready, job.ID)
		}
	}
	processed := 0
	for head := 0; head < len(ready); head++ {
		id := ready[head]
		processed++
		for _, dependent := range dependents[id] {
			indegree[dependent]--
			if indegree[dependent] == 0 {
				ready = append(ready, dependent)
			}
		}
	}
	if processed == len(jobs) {
		return nil
	}
	var cyclic []string
	for _, job := range jobs {
		if indegree[job.ID] > 0 {
			cyclic = append(cyclic, job.ID)
		}
	}
	sort.Strings(cyclic)
	diagnostics := make([]Diagnostic, 0, len(cyclic))
	for _, id := range cyclic {
		diagnostics = append(diagnostics, diagnostic("workflow.cycle", fmt.Sprintf("job %q is part of or depends on a dependency cycle", id), id))
	}
	return diagnostics
}

func validCondition(condition Condition) bool {
	return condition == OnSuccess || condition == OnFailure || condition == Always
}

func hasErrors(diagnostics []Diagnostic) bool {
	for _, item := range diagnostics {
		if item.Severity == SeverityError {
			return true
		}
	}
	return false
}

func cloneJobs(jobs []Job) []Job {
	cloned := make([]Job, len(jobs))
	for i, job := range jobs {
		cloned[i] = cloneJob(job)
	}
	return cloned
}

func cloneJob(job Job) Job {
	if job.Artifacts != nil {
		spec := *job.Artifacts
		spec.Paths = append([]string(nil), spec.Paths...)
		spec.Producers = append([]string(nil), spec.Producers...)
		job.Artifacts = &spec
	}
	if job.Group != nil {
		group := *job.Group
		job.Group = &group
	}
	if job.Secrets != nil {
		bindings := make(map[string]string, len(job.Secrets))
		for name, destination := range job.Secrets {
			bindings[name] = destination
		}
		job.Secrets = bindings
	}
	job.Action.Args = append([]string(nil), job.Action.Args...)
	if job.Action.Env != nil {
		env := make(map[string]string, len(job.Action.Env))
		for key, value := range job.Action.Env {
			env[key] = value
		}
		job.Action.Env = env
	}
	job.Dependencies = append([]Dependency(nil), job.Dependencies...)
	job.AllowFailureExitCodes = append([]int(nil), job.AllowFailureExitCodes...)
	if job.RetryPolicy != nil {
		policy := *job.RetryPolicy
		policy.When = append([]FailureKind(nil), policy.When...)
		policy.ExitCodes = append([]int(nil), policy.ExitCodes...)
		job.RetryPolicy = &policy
	}
	return job
}

func cloneVariableDefinitions(variables []VariableDefinition) []VariableDefinition {
	cloned := make([]VariableDefinition, len(variables))
	for i, variable := range variables {
		cloned[i] = variable
		cloned[i].Options = append([]string(nil), variable.Options...)
		if variable.Expand != nil {
			expand := *variable.Expand
			cloned[i].Expand = &expand
		}
	}
	return cloned
}
