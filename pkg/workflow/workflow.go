package workflow

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/secret"
)

type Condition string

const (
	OnSuccess Condition = "success"
	OnFailure Condition = "failure"
	Always    Condition = "always"
)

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

type Job struct {
	ID           string       `json:"id"`
	Description  string       `json:"description,omitempty"`
	Action       Command      `json:"command"`
	Group        *Group       `json:"group,omitempty"`
	Dependencies []Dependency `json:"dependencies,omitempty"`
	AllowFailure bool         `json:"allow_failure,omitempty"`
	Manual       bool         `json:"manual,omitempty"`
	Retries      int          `json:"retries,omitempty"`
	// Secrets maps logical binding names to destination environment variable names.
	Secrets map[string]string `json:"secrets,omitempty"`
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
	copyOfJobs := cloneJobs(jobs)
	diagnostics := validateJobs(copyOfJobs)
	if len(diagnostics) > 0 {
		return Workflow{}, newValidationError(diagnostics)
	}

	byID := make(map[string]int, len(copyOfJobs))
	for i, job := range copyOfJobs {
		byID[job.ID] = i
	}
	return Workflow{name: name, jobs: copyOfJobs, byID: byID, variables: cloneVariableDefinitions(variables)}, nil
}

func (w Workflow) Name() string {
	return w.name
}

func (w Workflow) Variables() []VariableDefinition {
	return cloneVariableDefinitions(w.variables)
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
	return validateJobs(cloneJobs(w.jobs))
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
	}

	if hasErrors(diagnostics) {
		return diagnostics
	}
	diagnostics = append(diagnostics, cycleDiagnostics(jobs, byID)...)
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
