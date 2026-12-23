package workflow

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/pathglob"
	"github.com/azinke/nodra/pkg/secret"
)

type Condition string

const (
	OnSuccess          Condition = "success"
	OnSuccessOrSkipped Condition = "success_or_skipped"
	OnFailure          Condition = "failure"
	Always             Condition = "always"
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
	Path string   `json:"path"`
	Args []string `json:"args,omitempty"`
	// Preview describes a generated command without changing its execution.
	Preview string `json:"preview,omitempty"`
	// PreviewAtRuntime routes runtime markers emitted by the command through Preview.
	PreviewAtRuntime bool `json:"preview_at_runtime,omitempty"`
	// PreviewLineStarts and PreviewLineEnds map Bash line markers to preview entries.
	PreviewLineStarts []int             `json:"preview_line_starts,omitempty"`
	PreviewLineEnds   []int             `json:"preview_line_ends,omitempty"`
	Dir               string            `json:"dir,omitempty"`
	Env               map[string]string `json:"env,omitempty"`
	Timeout           time.Duration     `json:"timeout_ns,omitempty"`
	Image             string            `json:"image,omitempty"`
	ImageEntrypoint   []string          `json:"image_entrypoint,omitempty"`
	ImageOptions      *ImageOptions     `json:"image_options,omitempty"`
	// UseImageShell discovers the shell inside the container for ShellStdin
	// scripts. Path remains the executable for host execution.
	UseImageShell bool `json:"use_image_shell,omitempty"`
}

// ImageOptions configures container execution independently of the source format.
type ImageOptions struct {
	PullPolicy []string `json:"pull_policy,omitempty"`
	Platform   string   `json:"platform,omitempty"`
	User       string   `json:"user,omitempty"`
	// ShellStdin sends the script in a shell command of the form [-e] -c SCRIPT
	// through stdin, preserving the image entrypoint unless explicitly overridden.
	ShellStdin bool `json:"shell_stdin,omitempty"`
}

// Service describes an auxiliary container. Aliases are its effective
// hostnames; Variables override the job environment for this service only.
type Service struct {
	Image      string            `json:"image"`
	Aliases    []string          `json:"aliases,omitempty"`
	Variables  map[string]string `json:"variables,omitempty"`
	Command    []string          `json:"command,omitempty"`
	Entrypoint []string          `json:"entrypoint,omitempty"`
	PullPolicy []string          `json:"pull_policy,omitempty"`
	Ports      []int             `json:"ports,omitempty"`
	Platform   string            `json:"platform,omitempty"`
	User       string            `json:"user,omitempty"`
}

type Group struct {
	Name  string `json:"name"`
	Order int    `json:"order"`
}

// WorkspacePlaceholder stands for the job's workspace root in command paths,
// arguments, directories and environment values. Backends substitute it with
// BindWorkspace once the attempt workspace is known.
const WorkspacePlaceholder = "{{nod.workspace}}"

// WorkspaceParentPlaceholder stands for the parent directory of the job's
// workspace root. BindWorkspace substitutes it like WorkspacePlaceholder.
const WorkspaceParentPlaceholder = "{{nod.workspace.parent}}"

// Attempt placeholders stand for values that differ in every execution attempt,
// so that plans stay deterministic. The engine substitutes them with BindAttempt
// when an attempt starts.
const (
	// AttemptIDPlaceholder stands for the attempt's positive decimal ID.
	AttemptIDPlaceholder = "{{nod.attempt.id}}"
	// AttemptStartPlaceholder stands for the attempt's start time in UTC.
	AttemptStartPlaceholder = "{{nod.attempt.started_at}}"
)

// ArtifactSpec keeps artifact selection separate from ordering dependencies.
// Paths and Exclude are workspace-relative pathglob patterns; a matching
// directory selects every regular file beneath it.
type ArtifactSpec struct {
	Paths     []string `json:"paths,omitempty"`
	Exclude   []string `json:"exclude,omitempty"`
	Untracked bool     `json:"untracked,omitempty"`
	// DotenvReports are uploaded independently of Paths and Exclude.
	DotenvReports []string `json:"dotenv_reports,omitempty"`
	// Reports preserve opaque report types and workspace-relative patterns.
	Reports  []artifact.Report `json:"reports,omitempty"`
	Name     string            `json:"name,omitempty"`
	ExposeAs string            `json:"expose_as,omitempty"`
	Access   string            `json:"access,omitempty"`
	Public   *bool             `json:"public,omitempty"`
	// ExpireIn is nil for the local default, or zero for never.
	ExpireIn *time.Duration `json:"expire_in_ns,omitempty"`
	// DotenvInputs are report patterns from selected artifact producers.
	DotenvInputs []string `json:"dotenv_inputs,omitempty"`
	// DotenvProtected names variables that imported reports must not replace.
	DotenvProtected []string      `json:"dotenv_protected,omitempty"`
	When            artifact.When `json:"when,omitempty"`
	Producers       []string      `json:"producers,omitempty"`
	// Upstream lists producers in ancestor runs of the same run tree. They
	// add no ordering: an ancestor's trigger job must start the consuming
	// run only after the producer finished. Their artifacts are restored
	// before those of Producers.
	Upstream []UpstreamProducer `json:"upstream,omitempty"`
	// Projects names artifact inputs supplied by a project artifact restorer.
	// They do not add ordering dependencies to the workflow.
	Projects []ProjectArtifact `json:"projects,omitempty"`
}

// UpstreamProducer names a job of an ancestor run whose artifacts a job
// consumes. The producer must have succeeded; Optional tolerates a producer
// that is absent from the ancestor run's plan.
type UpstreamProducer struct {
	RunID    string `json:"run_id"`
	JobID    string `json:"job"`
	Optional bool   `json:"optional,omitempty"`
}

type CachePolicy string

const (
	CachePull     CachePolicy = "pull"
	CachePush     CachePolicy = "push"
	CachePullPush CachePolicy = "pull-push"
)

// CacheSpec restores and saves workspace paths across runs under a key.
// FallbackKeys are tried in order when Key misses; only Key is saved.
type CacheSpec struct {
	Key          string        `json:"key"`
	FallbackKeys []string      `json:"fallback_keys,omitempty"`
	Paths        []string      `json:"paths"`
	Untracked    bool          `json:"untracked,omitempty"`
	Policy       CachePolicy   `json:"policy,omitempty"`
	When         artifact.When `json:"when,omitempty"`
}

// Pulls reports whether the cache is restored before the job runs.
func (spec CacheSpec) Pulls() bool { return spec.Policy != CachePush }

// Pushes reports whether the cache is saved after the job runs.
func (spec CacheSpec) Pushes() bool { return spec.Policy != CachePull }

// BindWorkspace substitutes the workspace placeholders for root in a command.
func BindWorkspace(command Command, root string) Command {
	return mapCommand(command, func(value string) string { return BindWorkspaceValue(value, root) })
}

// BindWorkspaceValue substitutes the workspace placeholders for root in value.
func BindWorkspaceValue(value, root string) string {
	parent := filepath.Dir(root)
	if strings.HasPrefix(root, "/") {
		// Container roots keep slashes on every host.
		parent = path.Dir(root)
	}
	return strings.NewReplacer(WorkspacePlaceholder, root, WorkspaceParentPlaceholder, parent).Replace(value)
}

// BindAttempt returns a copy of job with the attempt placeholders substituted in
// its commands, service variables, artifacts and caches. DotenvInputs name files
// of other attempts and stay unbound.
func BindAttempt(job Job, id, startedAt string) Job {
	job = CloneJob(job)
	bind := func(value string) string { return BindAttemptValue(value, id, startedAt) }
	bindAll := func(values []string) {
		for index, value := range values {
			values[index] = bind(value)
		}
	}
	job.Action = mapCommand(job.Action, bind)
	for index := range job.Steps {
		job.Steps[index].Command = mapCommand(job.Steps[index].Command, bind)
	}
	if job.Hooks != nil {
		for _, hooks := range [][]Command{job.Hooks.PreGetSources, job.Hooks.PostGetSources, job.Hooks.PreBuild, job.Hooks.PostBuild} {
			for index := range hooks {
				hooks[index] = mapCommand(hooks[index], bind)
			}
		}
	}
	for _, service := range job.Services {
		for name, value := range service.Variables {
			service.Variables[name] = bind(value)
		}
	}
	if spec := job.Artifacts; spec != nil {
		spec.Name = bind(spec.Name)
		bindAll(spec.Paths)
		bindAll(spec.Exclude)
		bindAll(spec.DotenvReports)
		for _, report := range spec.Reports {
			bindAll(report.Paths)
		}
	}
	for index := range job.Caches {
		spec := &job.Caches[index]
		spec.Key = bind(spec.Key)
		bindAll(spec.FallbackKeys)
		bindAll(spec.Paths)
	}
	return job
}

// BindAttemptValue substitutes the attempt placeholders in value.
func BindAttemptValue(value, id, startedAt string) string {
	return strings.NewReplacer(AttemptIDPlaceholder, id, AttemptStartPlaceholder, startedAt).Replace(value)
}

func cloneCommand(command Command) Command {
	return mapCommand(command, func(value string) string { return value })
}

// mapCommand returns a deep copy of command with bind applied to its strings.
func mapCommand(command Command, bind func(string) string) Command {
	command.Path = bind(command.Path)
	command.Preview = bind(command.Preview)
	command.Dir = bind(command.Dir)
	command.Args = append([]string(nil), command.Args...)
	command.PreviewLineStarts = append([]int(nil), command.PreviewLineStarts...)
	command.PreviewLineEnds = append([]int(nil), command.PreviewLineEnds...)
	for index, arg := range command.Args {
		command.Args[index] = bind(arg)
	}
	command.ImageEntrypoint = append([]string(nil), command.ImageEntrypoint...)
	for index, arg := range command.ImageEntrypoint {
		command.ImageEntrypoint[index] = bind(arg)
	}
	if command.ImageOptions != nil {
		options := *command.ImageOptions
		options.PullPolicy = append([]string(nil), options.PullPolicy...)
		command.ImageOptions = &options
	}
	if command.Env != nil {
		env := make(map[string]string, len(command.Env))
		for name, value := range command.Env {
			env[name] = bind(value)
		}
		command.Env = env
	}
	return command
}

type Job struct {
	Tags                  []string        `json:"tags,omitempty"`
	Steps                 []Step          `json:"steps,omitempty"`
	Trigger               *Trigger        `json:"trigger,omitempty"`
	PipelineStatus        *PipelineStatus `json:"pipeline_status,omitempty"`
	Environment           *Environment    `json:"environment,omitempty"`
	Pages                 *Pages          `json:"pages,omitempty"`
	Coverage              string          `json:"coverage,omitempty"`
	Hooks                 *Hooks          `json:"hooks,omitempty"`
	Requirements          []string        `json:"requirements,omitempty"`
	ID                    string          `json:"id"`
	Description           string          `json:"description,omitempty"`
	Action                Command         `json:"command"`
	Group                 *Group          `json:"group,omitempty"`
	Dependencies          []Dependency    `json:"dependencies,omitempty"`
	AllowFailure          bool            `json:"allow_failure,omitempty"`
	AllowFailureExitCodes []int           `json:"allow_failure_exit_codes,omitempty"`
	Manual                bool            `json:"manual,omitempty"`
	Retries               int             `json:"retries,omitempty"`
	RetryPolicy           *RetryPolicy    `json:"retry_policy,omitempty"`
	Delay                 time.Duration   `json:"delay_ns,omitempty"`
	ManualConfirmation    string          `json:"manual_confirmation,omitempty"`
	ResourceGroup         string          `json:"resource_group,omitempty"`
	Interruptible         bool            `json:"interruptible,omitempty"`
	// SkipReason explains why a job that can never run is planned; the engine skips it.
	SkipReason string `json:"skip_reason,omitempty"`
	// Secrets maps logical binding names to destination environment variable names.
	Secrets     map[string]string `json:"secrets,omitempty"`
	SecretFiles []string          `json:"secret_files,omitempty"`
	Artifacts   *ArtifactSpec     `json:"artifacts,omitempty"`
	Caches      []CacheSpec       `json:"caches,omitempty"`
	Services    []Service         `json:"services,omitempty"`
}

// PipelineStatus reads the latest pipeline on a project’s default branch.
type PipelineStatus struct {
	Project string `json:"project"`
}

type Step struct {
	Name    string  `json:"name,omitempty"`
	Command Command `json:"command"`
}

type Trigger struct {
	Workflow *Workflow    `json:"workflow,omitempty"`
	Source   *ChildSource `json:"source,omitempty"`
	// Workspace names a controller-authorized child workspace binding.
	Workspace string `json:"workspace,omitempty"`
	Strategy  string `json:"strategy,omitempty"`
	// RunID pre-assigns the child run identity when a frontend exposes it to
	// child jobs; empty lets the engine generate one. See ValidRunID.
	RunID string `json:"run_id,omitempty"`
}

// ValidRunID reports whether id has the form of an engine run identity:
// 32 lowercase hexadecimal characters.
func ValidRunID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

type Environment struct {
	Name             string        `json:"name"`
	URL              string        `json:"url,omitempty"`
	Action           string        `json:"action,omitempty"`
	OnStop           string        `json:"on_stop,omitempty"`
	AutoStopIn       time.Duration `json:"auto_stop_in_ns,omitempty"`
	AutoStopDisabled bool          `json:"auto_stop_disabled,omitempty"`
	DeploymentTier   string        `json:"deployment_tier,omitempty"`
}

type Hooks struct {
	PreGetSources  []Command `json:"pre_get_sources,omitempty"`
	PostGetSources []Command `json:"post_get_sources,omitempty"`
	PreBuild       []Command `json:"pre_build,omitempty"`
	PostBuild      []Command `json:"post_build,omitempty"`
}

// MaxPagesPathPrefix bounds Pages path prefixes, as GitLab does.
const MaxPagesPathPrefix = 63

// Pages deploys the static site under Publish from the job's artifacts once
// an attempt succeeds. Publish must also be listed in Artifacts.Paths, with or
// without a trailing slash. PathPrefix is already sanitized; empty selects
// the main deployment. Frontends resolve defaults: zero ExpireIn never expires.
type Pages struct {
	Publish    string        `json:"publish"`
	PathPrefix string        `json:"path_prefix,omitempty"`
	ExpireIn   time.Duration `json:"expire_in_ns,omitempty"`
}

// ValidPagesPathPrefix reports whether prefix is empty or a sanitized GitLab
// Pages path prefix: lowercase letters, digits, hyphens and periods, neither
// starting nor ending with a hyphen or period.
func ValidPagesPathPrefix(prefix string) bool {
	if prefix == "" {
		return true
	}
	if len(prefix) > MaxPagesPathPrefix || strings.Trim(prefix, "-.") != prefix {
		return false
	}
	for _, char := range prefix {
		if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '-' && char != '.' {
			return false
		}
	}
	return true
}

// ValidPagesPublish reports whether publish is a clean, slash-separated
// relative directory inside the workspace without glob metacharacters.
func ValidPagesPublish(publish string) bool {
	if publish == "" || publish == "." || len(publish) > 4096 || strings.ContainsAny(publish, "\x00\\*?[]{}") ||
		strings.HasPrefix(publish, "/") || publish == ".." || strings.HasPrefix(publish, "../") {
		return false
	}
	return path.Clean(publish) == publish
}

// ArtifactsInclude reports whether paths select the whole publish directory.
func (pages Pages) ArtifactsInclude(paths []string) bool {
	for _, value := range paths {
		if value == pages.Publish || value == pages.Publish+"/" {
			return true
		}
	}
	return false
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
	diagnostics = append(diagnostics, validateChildren(copyOfJobs, make(map[*Workflow]bool), 0, new(int))...)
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
	return CloneJob(w.jobs[index]), true
}

func (w Workflow) Len() int {
	return len(w.jobs)
}

func (w Workflow) Validate() []Diagnostic {
	diagnostics := validateJobs(cloneJobs(w.jobs))
	diagnostics = append(diagnostics, validateChildren(w.jobs, make(map[*Workflow]bool), 0, new(int))...)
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
		if strings.TrimSpace(job.Action.Path) == "" && len(job.Steps) == 0 && job.Trigger == nil && job.PipelineStatus == nil {
			diagnostics = append(diagnostics, diagnostic("workflow.command.path.empty", "command path must not be empty", job.ID))
		}
		diagnostics = append(diagnostics, validateExtensions(job)...)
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
				if err := validatePatterns(spec.Paths, spec.Exclude); err != nil {
					diagnostics = append(diagnostics, diagnostic("workflow.artifact.output", err.Error(), job.ID))
				}
			} else if len(spec.Exclude) != 0 && len(spec.DotenvReports) == 0 && len(spec.Reports) == 0 {
				diagnostics = append(diagnostics, diagnostic("workflow.artifact.output", "artifact exclusions require output paths", job.ID))
			}
			if len(spec.Paths) != 0 || len(spec.DotenvReports) != 0 || len(spec.Reports) != 0 {
				if !validWhen(spec.When) {
					diagnostics = append(diagnostics, diagnostic("workflow.artifact.output", fmt.Sprintf("unsupported artifact output condition %q", spec.When), job.ID))
				}
			} else if spec.When != "" {
				diagnostics = append(diagnostics, diagnostic("workflow.artifact.output", "artifact condition requires output paths", job.ID))
			}
			if err := validatePatterns(spec.DotenvReports, nil); err != nil {
				diagnostics = append(diagnostics, diagnostic("workflow.artifact.dotenv", err.Error(), job.ID))
			}
			if err := (artifact.Metadata{Name: spec.Name, ExposeAs: spec.ExposeAs, Access: spec.Access, Public: spec.Public, Reports: spec.Reports}).Validate(); err != nil {
				diagnostics = append(diagnostics, diagnostic("workflow.artifact.metadata", err.Error(), job.ID))
			}
			if spec.ExpireIn != nil && *spec.ExpireIn < 0 {
				diagnostics = append(diagnostics, diagnostic("workflow.artifact.expiration", "artifact expiration must be non-negative", job.ID))
			}
			for _, report := range spec.Reports {
				if report.Type == "dotenv" {
					diagnostics = append(diagnostics, diagnostic("workflow.artifact.report", "dotenv reports must use dotenv_reports", job.ID))
				}
				if err := validatePatterns(report.Paths, nil); err != nil {
					diagnostics = append(diagnostics, diagnostic("workflow.artifact.report", err.Error(), job.ID))
				}
			}
			if err := validatePatterns(spec.DotenvInputs, nil); err != nil {
				diagnostics = append(diagnostics, diagnostic("workflow.artifact.dotenv", err.Error(), job.ID))
			}
			for _, name := range spec.DotenvProtected {
				if strings.TrimSpace(name) == "" || strings.IndexByte(name, 0) >= 0 {
					diagnostics = append(diagnostics, diagnostic("workflow.artifact.dotenv", "protected dotenv environment names must be non-empty and NUL-free", job.ID))
					break
				}
			}
			if _, err := artifact.NewInput(spec.Producers); err != nil {
				diagnostics = append(diagnostics, diagnostic("workflow.artifact.input", err.Error(), job.ID))
			}
			if err := validateUpstream(spec.Upstream, len(spec.Producers)); err != nil {
				diagnostics = append(diagnostics, diagnostic("workflow.artifact.upstream", err.Error(), job.ID))
			}
			if err := validateProjectArtifacts(job); err != nil {
				diagnostics = append(diagnostics, diagnostic("workflow.artifact.project", err.Error(), job.ID))
			}
		}
		diagnostics = append(diagnostics, validateCaches(job)...)
		diagnostics = append(diagnostics, validateServices(job)...)
		if job.Action.Timeout < 0 {
			diagnostics = append(diagnostics, diagnostic("workflow.timeout.negative", "command timeout must not be negative", job.ID))
		}
		destinations := make(map[string]bool)
		secretDestinations := make(map[string]bool, len(job.Secrets))
		for binding, destination := range job.Secrets {
			if err := (secret.Ref{Scope: "default", Name: binding}).Validate(); err != nil {
				diagnostics = append(diagnostics, diagnostic("workflow.secret.binding", "invalid secret binding name", job.ID))
			}
			key := strings.ToUpper(destination)
			if !secret.ValidEnvName(destination) || destinations[key] {
				diagnostics = append(diagnostics, diagnostic("workflow.secret.environment", "secret destinations must be valid, distinct environment names", job.ID))
			}
			destinations[key] = true
			secretDestinations[destination] = true
			for name := range job.Action.Env {
				if strings.EqualFold(name, destination) {
					diagnostics = append(diagnostics, diagnostic("workflow.secret.conflict", "secret destination conflicts with command environment", job.ID))
				}
			}
		}
		fileDestinations := make(map[string]bool, len(job.SecretFiles))
		for _, destination := range job.SecretFiles {
			key := strings.ToUpper(destination)
			if !secret.ValidEnvName(destination) || fileDestinations[key] {
				diagnostics = append(diagnostics, diagnostic("workflow.secret.file", "secret file destinations must be valid, distinct environment names", job.ID))
				continue
			}
			if !secretDestinations[destination] {
				diagnostics = append(diagnostics, diagnostic("workflow.secret.file", "secret file destination must match a declared secret destination", job.ID))
			}
			fileDestinations[key] = true
		}
	}

	for _, job := range jobs {
		if env := job.Environment; env != nil && env.OnStop != "" {
			stop, exists := byID[env.OnStop]
			switch {
			case env.Action != "" && env.Action != "start":
				diagnostics = append(diagnostics, diagnostic("workflow.environment.stop", "on_stop requires a start environment action", job.ID))
			case !exists:
				diagnostics = append(diagnostics, diagnostic("workflow.environment.stop", fmt.Sprintf("environment stop job %q is missing from the workflow", env.OnStop), job.ID))
			case stop.Environment == nil || stop.Environment.Action != "stop" || stop.Environment.Name != env.Name:
				diagnostics = append(diagnostics, diagnostic("workflow.environment.stop", fmt.Sprintf("environment stop job %q must stop the same environment", env.OnStop), job.ID))
			}
		}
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
				if !exists || source.Artifacts == nil ||
					len(source.Artifacts.Paths) == 0 && len(source.Artifacts.DotenvReports) == 0 && len(source.Artifacts.Reports) == 0 {
					diagnostics = append(diagnostics, diagnostic("workflow.artifact.producer", fmt.Sprintf("artifact producer %q has no output", producer), job.ID))
					continue
				}
				ordered := false
				for _, dependency := range job.Dependencies {
					if dependency.JobID == producer {
						ordered = true
						break
					}
				}
				if !ordered {
					diagnostics = append(diagnostics, diagnostic("workflow.artifact.order", fmt.Sprintf("artifact producer %q requires an ordering dependency", producer), job.ID))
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
	return condition == OnSuccess || condition == OnSuccessOrSkipped || condition == OnFailure || condition == Always
}

func hasErrors(diagnostics []Diagnostic) bool {
	for _, item := range diagnostics {
		if item.Severity == SeverityError {
			return true
		}
	}
	return false
}

func validWhen(when artifact.When) bool {
	return when == "" || when == artifact.OnSuccess || when == artifact.OnFailure || when == artifact.Always
}

// MaxPathPatterns bounds each artifact or cache path and exclude list.
const MaxPathPatterns = 256

func validatePatterns(include, exclude []string) error {
	if len(include) > MaxPathPatterns || len(exclude) > MaxPathPatterns {
		return fmt.Errorf("path lists must contain at most %d patterns", MaxPathPatterns)
	}
	for _, pattern := range append(append([]string(nil), include...), exclude...) {
		if err := ValidatePathPattern(pattern); err != nil {
			return fmt.Errorf("invalid path pattern %q: %w", pattern, err)
		}
	}
	return nil
}

// ValidatePathPattern checks a workspace path pattern, which may contain
// attempt placeholders.
func ValidatePathPattern(pattern string) error {
	_, err := pathglob.Compile(BindAttemptValue(pattern, "1", "1"))
	return err
}

// ValidCacheKey reports whether key can name a cache entry.
func ValidCacheKey(key string) bool {
	return key != "" && len(key) <= 255 && key != "." && key != ".." &&
		!strings.ContainsAny(key, "/\\\x00") && strings.TrimSpace(key) == key
}

func validateCaches(job Job) []Diagnostic {
	var diagnostics []Diagnostic
	keys := make(map[string]bool, len(job.Caches))
	for _, spec := range job.Caches {
		invalid := func(message string) {
			diagnostics = append(diagnostics, diagnostic("workflow.cache.invalid", message, job.ID))
		}
		if !ValidCacheKey(spec.Key) {
			invalid(fmt.Sprintf("invalid cache key %q", spec.Key))
		}
		if keys[spec.Key] {
			invalid(fmt.Sprintf("duplicate cache key %q", spec.Key))
		}
		keys[spec.Key] = true
		for _, key := range spec.FallbackKeys {
			if !ValidCacheKey(key) {
				invalid(fmt.Sprintf("invalid cache fallback key %q", key))
			}
		}
		if len(spec.Paths) == 0 && !spec.Untracked {
			invalid("cache requires at least one path or untracked: true")
		} else if len(spec.Paths) > 0 {
			if err := validatePatterns(spec.Paths, nil); err != nil {
				invalid(err.Error())
			}
		}
		switch spec.Policy {
		case "", CachePull, CachePush, CachePullPush:
		default:
			invalid(fmt.Sprintf("unsupported cache policy %q", spec.Policy))
		}
		if !validWhen(spec.When) {
			invalid(fmt.Sprintf("unsupported cache condition %q", spec.When))
		}
	}
	return diagnostics
}

// ValidServiceAlias reports whether alias can be used as a service hostname.
// Underscores are allowed for providers that generate them in host aliases.
func ValidServiceAlias(alias string) bool {
	if alias == "" || len(alias) > 253 {
		return false
	}
	for _, label := range strings.Split(alias, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, character := range label {
			if character != '-' && character != '_' &&
				(character < 'a' || character > 'z') &&
				(character < 'A' || character > 'Z') &&
				(character < '0' || character > '9') {
				return false
			}
		}
	}
	return true
}

func validateServices(job Job) []Diagnostic {
	var diagnostics []Diagnostic
	invalid := func(message string) {
		diagnostics = append(diagnostics, diagnostic("workflow.service.invalid", message, job.ID))
	}
	aliases := make(map[string]bool)
	for _, service := range job.Services {
		if service.Image == "" || strings.IndexFunc(service.Image, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}) >= 0 {
			invalid("service image must be nonempty and contain no whitespace or control characters")
		}
		for _, alias := range service.Aliases {
			key := strings.ToLower(alias)
			if !ValidServiceAlias(alias) || aliases[key] {
				invalid(fmt.Sprintf("service alias %q must be a valid, unique hostname", alias))
			}
			aliases[key] = true
		}
		for name, value := range service.Variables {
			if name == "" || strings.ContainsAny(name, "=\x00") || strings.ContainsRune(value, 0) {
				invalid("service variables require nonempty names without '=' or NUL and NUL-free values")
			}
		}
		for _, values := range [][]string{service.Command, service.Entrypoint, {service.Platform, service.User}} {
			for _, value := range values {
				if strings.ContainsRune(value, 0) {
					invalid("service command, entrypoint, platform and user must be NUL-free")
				}
			}
		}
		for _, policy := range service.PullPolicy {
			if policy != "always" && policy != "if-not-present" && policy != "never" {
				invalid("service pull policy must be always, if-not-present or never")
			}
		}
	}
	return diagnostics
}

func cloneJobs(jobs []Job) []Job {
	return cloneJobsGraph(jobs, make(map[*Workflow]*Workflow))
}

func cloneJobsGraph(jobs []Job, seen map[*Workflow]*Workflow) []Job {
	cloned := make([]Job, len(jobs))
	for i, job := range jobs {
		cloned[i] = cloneJobGraph(job, seen)
	}
	return cloned
}

// CloneJob returns a deep copy of job.
func CloneJob(job Job) Job {
	return cloneJobGraph(job, make(map[*Workflow]*Workflow))
}

func cloneJobGraph(job Job, seen map[*Workflow]*Workflow) Job {
	job.Tags = append([]string(nil), job.Tags...)
	job.Requirements = append([]string(nil), job.Requirements...)
	job.Steps = append([]Step(nil), job.Steps...)
	for i := range job.Steps {
		job.Steps[i].Command = cloneCommand(job.Steps[i].Command)
	}
	if job.Hooks != nil {
		hooks := *job.Hooks
		hooks.PreGetSources = append([]Command(nil), hooks.PreGetSources...)
		hooks.PostGetSources = append([]Command(nil), hooks.PostGetSources...)
		hooks.PreBuild = append([]Command(nil), hooks.PreBuild...)
		hooks.PostBuild = append([]Command(nil), hooks.PostBuild...)
		for i := range hooks.PreGetSources {
			hooks.PreGetSources[i] = cloneCommand(hooks.PreGetSources[i])
		}
		for i := range hooks.PostGetSources {
			hooks.PostGetSources[i] = cloneCommand(hooks.PostGetSources[i])
		}
		for i := range hooks.PreBuild {
			hooks.PreBuild[i] = cloneCommand(hooks.PreBuild[i])
		}
		for i := range hooks.PostBuild {
			hooks.PostBuild[i] = cloneCommand(hooks.PostBuild[i])
		}
		job.Hooks = &hooks
	}
	if job.Environment != nil {
		env := *job.Environment
		job.Environment = &env
	}
	if job.Pages != nil {
		pages := *job.Pages
		job.Pages = &pages
	}
	if job.PipelineStatus != nil {
		status := *job.PipelineStatus
		job.PipelineStatus = &status
	}
	if job.Trigger != nil {
		trigger := *job.Trigger
		if trigger.Source != nil {
			source := *trigger.Source
			source.Artifacts = append([]SourceArtifact(nil), source.Artifacts...)
			trigger.Source = &source
		}
		if source := trigger.Workflow; source != nil {
			snapshot, ok := seen[source]
			if !ok {
				snapshot = &Workflow{name: source.name, policies: source.policies,
					variables: cloneVariableDefinitions(source.variables), byID: make(map[string]int, len(source.byID))}
				seen[source] = snapshot
				snapshot.jobs = cloneJobsGraph(source.jobs, seen)
				for id, index := range source.byID {
					snapshot.byID[id] = index
				}
			}
			trigger.Workflow = snapshot
		}
		job.Trigger = &trigger
	}
	if job.Artifacts != nil {
		spec := *job.Artifacts
		spec.Paths = append([]string(nil), spec.Paths...)
		spec.Exclude = append([]string(nil), spec.Exclude...)
		spec.DotenvReports = append([]string(nil), spec.DotenvReports...)
		metadata := (artifact.Metadata{Reports: spec.Reports, Public: spec.Public}).Clone()
		spec.Reports, spec.Public = metadata.Reports, metadata.Public
		if spec.ExpireIn != nil {
			value := *spec.ExpireIn
			spec.ExpireIn = &value
		}
		spec.DotenvInputs = append([]string(nil), spec.DotenvInputs...)
		spec.DotenvProtected = append([]string(nil), spec.DotenvProtected...)
		spec.Producers = append([]string(nil), spec.Producers...)
		spec.Upstream = append([]UpstreamProducer(nil), spec.Upstream...)
		spec.Projects = append([]ProjectArtifact(nil), spec.Projects...)
		job.Artifacts = &spec
	}

	if job.Caches != nil {
		caches := make([]CacheSpec, len(job.Caches))
		for index, spec := range job.Caches {
			spec.FallbackKeys = append([]string(nil), spec.FallbackKeys...)
			spec.Paths = append([]string(nil), spec.Paths...)
			caches[index] = spec
		}
		job.Caches = caches
	}
	if job.Services != nil {
		services := make([]Service, len(job.Services))
		for index, service := range job.Services {
			service.Aliases = append([]string(nil), service.Aliases...)
			service.Command = append([]string(nil), service.Command...)
			service.Entrypoint = append([]string(nil), service.Entrypoint...)
			service.PullPolicy = append([]string(nil), service.PullPolicy...)
			service.Ports = append([]int(nil), service.Ports...)
			if service.Variables != nil {
				variables := make(map[string]string, len(service.Variables))
				for name, value := range service.Variables {
					variables[name] = value
				}
				service.Variables = variables
			}
			services[index] = service
		}
		job.Services = services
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
	job.SecretFiles = append([]string(nil), job.SecretFiles...)
	job.Action = cloneCommand(job.Action)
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

// validateUpstream checks upstream producer identities. Together with local
// producers they are bounded like any artifact input.
func validateUpstream(upstream []UpstreamProducer, local int) error {
	if local+len(upstream) > 50 {
		return fmt.Errorf("artifact input must contain no more than 50 producers")
	}
	seen := make(map[UpstreamProducer]bool, len(upstream))
	for _, producer := range upstream {
		if !ValidRunID(producer.RunID) {
			return fmt.Errorf("upstream producer %q needs a run ID of 32 lowercase hexadecimal characters", producer.JobID)
		}
		if _, err := artifact.NewInput([]string{producer.JobID}); err != nil {
			return err
		}
		key := UpstreamProducer{RunID: producer.RunID, JobID: producer.JobID}
		if seen[key] {
			return fmt.Errorf("duplicate upstream producer %q of run %s", producer.JobID, producer.RunID)
		}
		seen[key] = true
	}
	return nil
}

func validateExtensions(job Job) []Diagnostic {
	var diagnostics []Diagnostic
	invalid := func(message string) {
		diagnostics = append(diagnostics, diagnostic("workflow.extension.invalid", message, job.ID))
	}
	for _, list := range [][]string{job.Tags, job.Requirements} {
		seen := make(map[string]bool)
		for _, value := range list {
			if strings.TrimSpace(value) == "" || strings.IndexByte(value, 0) >= 0 || seen[value] {
				invalid("tags and requirements must be nonempty, NUL-free and unique")
			}
			seen[value] = true
		}
	}
	checkCommand := func(command Command) {
		if strings.TrimSpace(command.Path) == "" || command.Timeout < 0 {
			invalid("step and hook commands require a path and nonnegative timeout")
		}
		for name := range command.Env {
			for _, destination := range job.Secrets {
				if strings.EqualFold(name, destination) {
					invalid("secret destination conflicts with step or hook environment")
				}
			}
		}
	}
	for _, step := range job.Steps {
		if strings.IndexByte(step.Name, 0) >= 0 {
			invalid("step names must be NUL-free")
		}
		checkCommand(step.Command)
	}
	if job.Hooks != nil {
		for _, command := range job.Hooks.PreGetSources {
			checkCommand(command)
		}
		for _, command := range job.Hooks.PostGetSources {
			checkCommand(command)
		}
		for _, command := range job.Hooks.PreBuild {
			checkCommand(command)
		}
		for _, command := range job.Hooks.PostBuild {
			checkCommand(command)
		}
	}
	if status := job.PipelineStatus; status != nil {
		if strings.TrimSpace(status.Project) != status.Project || status.Project == "" || len(status.Project) > 1024 ||
			strings.ContainsAny(status.Project, "\x00\r\n\t") {
			invalid("pipeline status requires a bounded non-empty project identifier")
		}
		if job.Trigger != nil || job.Action.Path != "" || len(job.Steps) > 0 || len(job.Tags) > 0 ||
			len(job.Secrets) > 0 || len(job.SecretFiles) > 0 || job.Artifacts != nil || len(job.Caches) > 0 || len(job.Services) > 0 ||
			job.Hooks != nil || job.Environment != nil || job.Pages != nil || job.Coverage != "" ||
			len(job.Action.Args) > 0 || len(job.Action.Env) > 0 || job.Action.Image != "" || len(job.Action.ImageEntrypoint) > 0 ||
			job.Action.ImageOptions != nil || job.Action.Dir != "" {
			invalid("pipeline status jobs cannot execute a command or trigger, or own runner tags, secrets, files, services, hooks, environments, Pages, or coverage")
		}
	}
	if job.Trigger != nil {
		if (job.Trigger.Workflow == nil) == (job.Trigger.Source == nil) {
			invalid("trigger requires exactly one embedded workflow or deferred source")
		}
		if job.Trigger.Source != nil {
			if err := job.Trigger.Source.Validate(); err != nil {
				invalid(err.Error())
			}
		}
		if len(job.Trigger.Workspace) > 4096 || strings.ContainsRune(job.Trigger.Workspace, 0) {
			invalid("trigger workspace binding must be bounded and NUL-free")
		}
		if len(job.Steps) != 0 || job.Action.Path != "" {
			invalid("trigger cannot also execute a command or steps")
		}
		if len(job.Tags) > 0 || len(job.Secrets) > 0 || len(job.SecretFiles) > 0 || job.Artifacts != nil || len(job.Caches) > 0 || len(job.Services) > 0 ||
			job.Hooks != nil || job.Environment != nil || job.Pages != nil || job.Coverage != "" ||
			len(job.Action.Args) > 0 || len(job.Action.Env) > 0 || job.Action.Image != "" || len(job.Action.ImageEntrypoint) > 0 ||
			job.Action.ImageOptions != nil || job.Action.Dir != "" {
			invalid("trigger jobs cannot own runner tags, secrets, artifacts, caches, services, hooks, environments, Pages, coverage, or command arguments/environment/image/directory; declare these on child jobs")
		}
		switch job.Trigger.Strategy {
		case "", "mirror", "depend":
		default:
			invalid("unknown trigger strategy")
		}
		if job.Trigger.RunID != "" {
			if !ValidRunID(job.Trigger.RunID) {
				invalid("trigger run ID must be 32 lowercase hexadecimal characters")
			}
			if job.Retries > 0 {
				invalid("trigger with a pre-assigned run ID cannot be retried")
			}
		}
	}
	if job.Coverage != "" {
		if len(job.Coverage) > 8192 {
			invalid("coverage regexp exceeds 8192 bytes")
		} else if _, err := regexp.Compile(job.Coverage); err != nil {
			invalid("invalid coverage regexp: " + err.Error())
		}
	}
	if env := job.Environment; env != nil {
		if strings.TrimSpace(env.Name) == "" || strings.ContainsAny(env.Name+env.URL+env.OnStop, "\x00") || env.AutoStopIn < 0 {
			invalid("environment requires a name, NUL-free metadata and nonnegative auto-stop duration")
		}
		if env.AutoStopDisabled && env.AutoStopIn > 0 || env.Action == "stop" && (env.AutoStopDisabled || env.AutoStopIn > 0) {
			invalid("environment stop settings conflict with the action or duration")
		}
		switch env.Action {
		case "", "start", "prepare", "stop", "verify", "access":
		default:
			invalid("unknown environment action")
		}
		if tier := env.DeploymentTier; tier != "" && (len(tier) > 255 || strings.TrimSpace(tier) == "" ||
			!utf8.ValidString(tier) || strings.ContainsFunc(tier, unicode.IsControl)) {
			invalid("environment deployment tier must be nonblank UTF-8 text of at most 255 bytes without control characters")
		}
	}
	if pages := job.Pages; pages != nil {
		if !ValidPagesPublish(pages.Publish) || !ValidPagesPathPrefix(pages.PathPrefix) || pages.ExpireIn < 0 {
			invalid("pages requires a clean relative publish directory, a sanitized path prefix and a nonnegative expiry")
		}
		if job.Artifacts == nil || !pages.ArtifactsInclude(job.Artifacts.Paths) || job.Artifacts.When == artifact.OnFailure {
			invalid("pages requires artifacts that include the publish directory and are kept on success")
		}
	}
	return diagnostics
}

func validateChildren(jobs []Job, active map[*Workflow]bool, depth int, count *int) []Diagnostic {
	var diagnostics []Diagnostic
	for _, job := range jobs {
		if job.Trigger == nil || job.Trigger.Workflow == nil {
			continue
		}
		child := job.Trigger.Workflow
		*count++
		if active[child] || depth >= 8 || *count > 128 {
			diagnostics = append(diagnostics, diagnostic("workflow.trigger.limit", "child workflow cycle or depth/count limit exceeded (8/128)", job.ID))
			continue
		}
		if len(child.jobs) == 0 {
			diagnostics = append(diagnostics, diagnostic("workflow.trigger.empty", "child workflow must not be empty", job.ID))
		}
		active[child] = true
		diagnostics = append(diagnostics, validateJobs(child.jobs)...)
		diagnostics = append(diagnostics, validatePolicies(child.policies)...)
		diagnostics = append(diagnostics, validateChildren(child.jobs, active, depth+1, count)...)
		delete(active, child)
	}
	return diagnostics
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
