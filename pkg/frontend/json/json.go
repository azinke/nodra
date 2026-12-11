package json

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

const MaxSourceBytes = 8 << 20

type Frontend struct{}

type document struct {
	Version   int                           `json:"version"`
	Name      string                        `json:"name"`
	Variables map[string]variableDefinition `json:"variables"`
	Policies  workflow.Policies             `json:"policies"`
	Jobs      []job                         `json:"jobs"`
}

type job struct {
	ID                    string                   `json:"id"`
	Description           string                   `json:"description"`
	Command               command                  `json:"command"`
	Dependencies          []dependency             `json:"dependencies"`
	AllowFailure          bool                     `json:"allow_failure"`
	AllowFailureExitCodes []int                    `json:"allow_failure_exit_codes"`
	Manual                bool                     `json:"manual"`
	Retries               int                      `json:"retries"`
	RetryPolicy           *workflow.RetryPolicy    `json:"retry_policy"`
	Delay                 string                   `json:"delay"`
	ManualConfirmation    string                   `json:"manual_confirmation"`
	ResourceGroup         string                   `json:"resource_group"`
	Interruptible         bool                     `json:"interruptible"`
	Secrets               map[string]string        `json:"secrets"`
	SecretFiles           []string                 `json:"secret_files"`
	Artifacts             *workflow.ArtifactSpec   `json:"artifacts"`
	Caches                []workflow.CacheSpec     `json:"caches"`
	Tags                  []string                 `json:"tags"`
	Steps                 []step                   `json:"steps"`
	Trigger               *trigger                 `json:"trigger"`
	PipelineStatus        *workflow.PipelineStatus `json:"pipeline_status"`
	Environment           *environment             `json:"environment"`
	Coverage              string                   `json:"coverage"`
	Hooks                 *hooks                   `json:"hooks"`
	Requirements          []string                 `json:"requirements"`
	Pages                 *pages                   `json:"pages"`
}

type pages struct {
	Publish    string `json:"publish"`
	PathPrefix string `json:"path_prefix"`
	ExpireIn   string `json:"expire_in"`
}

type step struct {
	Name    string  `json:"name"`
	Command command `json:"command"`
}

type trigger struct {
	Workflow *document `json:"workflow"`
	Strategy string    `json:"strategy"`
}

type environment struct {
	Name           string  `json:"name"`
	URL            string  `json:"url"`
	Action         string  `json:"action"`
	OnStop         string  `json:"on_stop"`
	AutoStopIn     string  `json:"auto_stop_in"`
	DeploymentTier *string `json:"deployment_tier"`
}

type hooks struct {
	PreGetSources  []command `json:"pre_get_sources"`
	PostGetSources []command `json:"post_get_sources"`
	PreBuild       []command `json:"pre_build"`
	PostBuild      []command `json:"post_build"`
}

type variableDefinition struct {
	Description string   `json:"description"`
	Options     []string `json:"options"`
	Expand      *bool    `json:"expand"`
}

type command struct {
	Path            string                 `json:"path"`
	Args            []string               `json:"args"`
	Dir             string                 `json:"dir"`
	Env             map[string]string      `json:"env"`
	Timeout         string                 `json:"timeout"`
	Image           string                 `json:"image"`
	ImageEntrypoint []string               `json:"image_entrypoint"`
	ImageOptions    *workflow.ImageOptions `json:"image_options"`
}

type dependency struct {
	JobID     string             `json:"job"`
	Condition workflow.Condition `json:"condition"`
	Optional  bool               `json:"optional"`
}

func (Frontend) Load(ctx context.Context, request engine.LoadRequest) (engine.LoadResult, error) {
	if err := ctx.Err(); err != nil {
		return engine.LoadResult{}, err
	}
	path := request.File
	if !filepath.IsAbs(path) {
		path = filepath.Join(request.Workspace, path)
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return engine.LoadResult{}, fmt.Errorf("resolve workflow file: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return engine.LoadResult{}, fmt.Errorf("inspect workflow: %w", err)
	}
	if !info.Mode().IsRegular() {
		return invalid("frontend.source.type", "workflow must be a regular local file", ""), nil
	}
	if info.Size() > MaxSourceBytes {
		return invalid("frontend.source.size", "workflow exceeds 8 MiB", ""), nil
	}
	file, err := os.Open(path)
	if err != nil {
		return engine.LoadResult{}, fmt.Errorf("open workflow: %w", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(file, MaxSourceBytes+1))
	closeErr := file.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return engine.LoadResult{}, fmt.Errorf("read workflow: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return engine.LoadResult{}, err
	}
	if len(data) > MaxSourceBytes {
		return invalid("frontend.source.size", "workflow exceeds 8 MiB", ""), nil
	}
	if err := validateMembers(data); err != nil {
		return invalid("frontend.json.invalid", err.Error(), ""), nil
	}
	var doc document
	decoder := stdjson.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return invalid("frontend.json.invalid", err.Error(), ""), nil
	}
	wf, diagnostics, err := compileDocument(ctx, doc, 0)
	if err != nil {
		return engine.LoadResult{}, err
	}
	if len(diagnostics) > 0 {
		return engine.LoadResult{Diagnostics: diagnostics}, nil
	}
	digest := sha256.Sum256(data)
	if err := ctx.Err(); err != nil {
		return engine.LoadResult{}, err
	}
	return engine.LoadResult{Workflow: wf, Sources: []engine.Source{{Identity: path, Digest: hex.EncodeToString(digest[:])}}}, nil
}

func compileDocument(ctx context.Context, doc document, depth int) (workflow.Workflow, []workflow.Diagnostic, error) {
	fail := func(code, message, jobID string) (workflow.Workflow, []workflow.Diagnostic, error) {
		return workflow.Workflow{}, invalid(code, message, jobID).Diagnostics, nil
	}
	if depth > 8 {
		return fail("frontend.trigger.depth", "child pipelines exceed 8 levels", "")
	}
	if doc.Version != 1 {
		return fail("frontend.version", "workflow version must be 1", "")
	}
	if len(doc.Jobs) == 0 {
		return fail("frontend.jobs.empty", "workflow must contain at least one job", "")
	}
	jobs := make([]workflow.Job, 0, len(doc.Jobs))
	for _, item := range doc.Jobs {
		if err := ctx.Err(); err != nil {
			return workflow.Workflow{}, nil, err
		}
		action, err := compileCommand(item.Command)
		if err != nil {
			return fail("frontend.timeout", err.Error(), item.ID)
		}
		var delay time.Duration
		if item.Delay != "" {
			delay, err = time.ParseDuration(item.Delay)
			if err != nil || delay < 0 {
				return fail("frontend.delay", "delay must be a non-negative Go duration", item.ID)
			}
		}
		if item.Artifacts != nil && len(item.Artifacts.Upstream) > 0 {
			return fail("frontend.artifacts.upstream", "artifacts:upstream is not supported because JSON workflows cannot assign run IDs", item.ID)
		}
		deps := make([]workflow.Dependency, len(item.Dependencies))
		for i, dep := range item.Dependencies {
			condition := dep.Condition
			if condition == "" {
				condition = workflow.OnSuccess
			}
			deps[i] = workflow.Dependency{JobID: dep.JobID, Condition: condition, Optional: dep.Optional}
		}
		lowered := workflow.Job{
			ID: item.ID, Description: item.Description, Action: action,
			Dependencies: deps, AllowFailure: item.AllowFailure, AllowFailureExitCodes: item.AllowFailureExitCodes,
			Manual: item.Manual, Retries: item.Retries, RetryPolicy: item.RetryPolicy, Delay: delay,
			ManualConfirmation: item.ManualConfirmation, ResourceGroup: item.ResourceGroup, Interruptible: item.Interruptible,
			Secrets: item.Secrets, SecretFiles: item.SecretFiles, Artifacts: item.Artifacts, Caches: item.Caches,
			Tags: item.Tags, Coverage: item.Coverage, Requirements: item.Requirements, PipelineStatus: item.PipelineStatus,
		}
		for _, rawStep := range item.Steps {
			command, err := compileCommand(rawStep.Command)
			if err != nil {
				return fail("frontend.step.invalid", err.Error(), item.ID)
			}
			lowered.Steps = append(lowered.Steps, workflow.Step{Name: rawStep.Name, Command: command})
		}
		if item.Trigger != nil {
			if item.Trigger.Workflow == nil {
				return fail("frontend.trigger.invalid", "trigger requires an embedded workflow", item.ID)
			}
			child, diagnostics, err := compileDocument(ctx, *item.Trigger.Workflow, depth+1)
			if err != nil || len(diagnostics) > 0 {
				return workflow.Workflow{}, diagnostics, err
			}
			lowered.Trigger = &workflow.Trigger{Workflow: &child, Strategy: item.Trigger.Strategy}
		}
		if item.Environment != nil {
			spec := item.Environment
			tier := ""
			if spec.DeploymentTier != nil {
				tier = *spec.DeploymentTier
				if tier == "" {
					return fail("frontend.environment.invalid", "deployment_tier must be non-empty when present", item.ID)
				}
			}
			autoStop := time.Duration(0)
			if spec.AutoStopIn != "" && spec.AutoStopIn != "never" {
				autoStop, err = time.ParseDuration(spec.AutoStopIn)
				if err != nil || autoStop <= 0 {
					return fail("frontend.environment.invalid", "auto_stop_in must be never or a positive Go duration", item.ID)
				}
			}
			lowered.Environment = &workflow.Environment{
				Name: spec.Name, URL: spec.URL, Action: spec.Action, OnStop: spec.OnStop,
				AutoStopIn: autoStop, AutoStopDisabled: spec.AutoStopIn == "never", DeploymentTier: tier,
			}
		}
		if item.Pages != nil {
			spec := workflow.Pages{Publish: item.Pages.Publish, PathPrefix: item.Pages.PathPrefix}
			if spec.Publish == "" {
				spec.Publish = "public"
			}
			if spec.PathPrefix != "" {
				// Like GitLab, prefix deployments expire after a day by default.
				spec.ExpireIn = 24 * time.Hour
			}
			if item.Pages.ExpireIn == "never" {
				spec.ExpireIn = 0
			} else if item.Pages.ExpireIn != "" {
				spec.ExpireIn, err = time.ParseDuration(item.Pages.ExpireIn)
				if err != nil || spec.ExpireIn <= 0 {
					return fail("frontend.pages.invalid", "pages expire_in must be never or a positive Go duration", item.ID)
				}
			}
			// Like GitLab, the publish directory is always kept as an artifact.
			if lowered.Artifacts == nil {
				lowered.Artifacts = &workflow.ArtifactSpec{}
			}
			if !spec.ArtifactsInclude(lowered.Artifacts.Paths) {
				lowered.Artifacts.Paths = append(lowered.Artifacts.Paths, spec.Publish)
			}
			lowered.Pages = &spec
		}
		if item.Hooks != nil {
			hooks := &workflow.Hooks{}
			compileHooks := []struct {
				raw []command
				out *[]workflow.Command
			}{
				{item.Hooks.PreGetSources, &hooks.PreGetSources},
				{item.Hooks.PostGetSources, &hooks.PostGetSources},
				{item.Hooks.PreBuild, &hooks.PreBuild},
				{item.Hooks.PostBuild, &hooks.PostBuild},
			}
			for _, hook := range compileHooks {
				for _, rawHook := range hook.raw {
					command, err := compileCommand(rawHook)
					if err != nil {
						return fail("frontend.hook.invalid", err.Error(), item.ID)
					}
					*hook.out = append(*hook.out, command)
				}
			}
			if len(hooks.PreGetSources)+len(hooks.PostGetSources)+len(hooks.PreBuild)+len(hooks.PostBuild) == 0 {
				return fail("frontend.hook.invalid", "hooks must contain at least one command", item.ID)
			}
			lowered.Hooks = hooks
		}
		jobs = append(jobs, lowered)
	}
	variableNames := make([]string, 0, len(doc.Variables))
	for name := range doc.Variables {
		variableNames = append(variableNames, name)
	}
	sort.Strings(variableNames)
	variables := make([]workflow.VariableDefinition, 0, len(doc.Variables))
	for _, name := range variableNames {
		definition := doc.Variables[name]
		variables = append(variables, workflow.VariableDefinition{
			Name: name, Description: definition.Description, Options: definition.Options, Expand: definition.Expand,
		})
	}
	wf, err := workflow.NewWithPolicies(jobs, doc.Name, variables, doc.Policies)
	if err != nil {
		var validation *workflow.ValidationError
		if errors.As(err, &validation) {
			return workflow.Workflow{}, validation.Diagnostics(), nil
		}
		return workflow.Workflow{}, nil, err
	}
	return wf, nil, nil
}

func compileCommand(raw command) (workflow.Command, error) {
	var timeout time.Duration
	if raw.Timeout != "" {
		value, err := time.ParseDuration(raw.Timeout)
		if err != nil || value < 0 {
			return workflow.Command{}, errors.New("timeout must be a non-negative Go duration")
		}
		timeout = value
	}
	return workflow.Command{
		Path: raw.Path, Args: raw.Args, Dir: raw.Dir, Env: raw.Env, Timeout: timeout,
		Image: raw.Image, ImageEntrypoint: raw.ImageEntrypoint, ImageOptions: raw.ImageOptions,
	}, nil
}

func invalid(code, message, jobID string) engine.LoadResult {
	return engine.LoadResult{Diagnostics: []workflow.Diagnostic{{
		Severity: workflow.SeverityError, Code: code, Message: message, JobID: jobID,
	}}}
}

// Check exact schema spelling as encoding/json also accepts case-folded names.
func validateMembers(data []byte) error {
	decoder := stdjson.NewDecoder(bytes.NewReader(data))
	var value func(string, int) error
	value = func(kind string, depth int) error {
		if depth > 16 {
			return errors.New("workflow JSON nesting exceeds 16 levels")
		}
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		if token == nil {
			return errors.New("workflow JSON values must not be null; omit optional fields instead")
		}
		delim, ok := token.(stdjson.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := make(map[string]bool)
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok {
					return errors.New("object key must be a string")
				}
				if seen[name] {
					return fmt.Errorf("duplicate JSON member %q", name)
				}
				if !knownMember(kind, name) {
					return fmt.Errorf("unknown JSON member %q in %s", name, kind)
				}
				seen[name] = true
				child := "scalar"
				if kind == "variable_map" {
					child = "variable"
				}
				switch name {
				case "jobs":
					child = "job"
				case "policies":
					child = "policies"
				case "variables":
					child = "variable_map"
				case "command":
					child = "command"
				case "image_options":
					child = "image_options"
				case "steps":
					child = "step"
				case "trigger":
					child = "trigger"
				case "pipeline_status":
					child = "pipeline_status"
				case "workflow":
					if kind == "trigger" {
						child = "document"
					}
				case "environment":
					child = "environment"
				case "hooks":
					child = "hooks"
				case "pre_get_sources", "post_get_sources", "pre_build", "post_build":
					child = "command"
				case "dependencies":
					child = "dependency"
				case "env":
					child = "env"
				case "secrets":
					child = "env"
				case "auto_cancel":
					child = "auto_cancel"
				case "retry_policy":
					child = "retry_policy"
				case "artifacts":
					child = "artifacts"
				case "projects":
					child = "artifact_project"
				case "caches":
					child = "cache"
				case "pages":
					child = "pages"
				case "when":
					if kind == "retry_policy" {
						child = "failure_kinds"
					}
				}
				if err := value(child, depth+1); err != nil {
					return err
				}
			}
		case '[':
			for decoder.More() {
				if err := value(kind, depth+1); err != nil {
					return err
				}
			}
		default:
			return errors.New("unexpected JSON delimiter")
		}
		_, err = decoder.Token()
		return err
	}
	if err := value("document", 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err == nil {
			return errors.New("workflow must contain exactly one JSON document")
		}
		return err
	}
	return nil
}

func knownMember(kind, key string) bool {
	switch kind {
	case "document":
		return key == "version" || key == "name" || key == "variables" || key == "policies" || key == "jobs"
	case "job":
		switch key {
		case "id", "description", "command", "dependencies", "allow_failure", "allow_failure_exit_codes",
			"manual", "manual_confirmation", "retries", "retry_policy", "delay", "resource_group",
			"interruptible", "secrets", "secret_files", "artifacts", "caches", "tags", "steps", "trigger",
			"environment", "coverage", "hooks", "requirements", "pages", "pipeline_status":
			return true
		}
	case "step":
		return key == "name" || key == "command"
	case "trigger":
		return key == "workflow" || key == "strategy"
	case "pipeline_status":
		return key == "project"
	case "environment":
		return key == "name" || key == "url" || key == "action" || key == "on_stop" || key == "auto_stop_in" || key == "deployment_tier"
	case "hooks":
		return key == "pre_get_sources" || key == "post_get_sources" || key == "pre_build" || key == "post_build"
	case "pages":
		return key == "publish" || key == "path_prefix" || key == "expire_in"
	case "artifacts":
		return key == "paths" || key == "exclude" || key == "untracked" || key == "when" || key == "producers" || key == "projects"
	case "artifact_project":
		return key == "project" || key == "ref" || key == "job"
	case "cache":
		switch key {
		case "key", "fallback_keys", "paths", "policy", "when", "untracked":
			return true
		}
	case "policies":
		return key == "auto_cancel"
	case "auto_cancel":
		return key == "on_new_commit" || key == "on_job_failure"
	case "retry_policy":
		return key == "when" || key == "exit_codes"
	case "failure_kinds":
		return true
	case "variable":
		switch key {
		case "description", "options", "expand":
			return true
		}
	case "variable_map":
		return true
	case "command":
		switch key {
		case "path", "args", "dir", "env", "timeout", "image", "image_entrypoint", "image_options":
			return true
		}
	case "image_options":
		return key == "pull_policy" || key == "platform" || key == "user" || key == "shell_stdin"
	case "dependency":
		return key == "job" || key == "condition" || key == "optional"
	case "env":
		return true
	}
	return false
}
