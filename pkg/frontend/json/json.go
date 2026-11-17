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
	ID                    string                 `json:"id"`
	Description           string                 `json:"description"`
	Command               command                `json:"command"`
	Dependencies          []dependency           `json:"dependencies"`
	AllowFailure          bool                   `json:"allow_failure"`
	AllowFailureExitCodes []int                  `json:"allow_failure_exit_codes"`
	Manual                bool                   `json:"manual"`
	Retries               int                    `json:"retries"`
	RetryPolicy           *workflow.RetryPolicy  `json:"retry_policy"`
	Delay                 string                 `json:"delay"`
	ManualConfirmation    string                 `json:"manual_confirmation"`
	ResourceGroup         string                 `json:"resource_group"`
	Interruptible         bool                   `json:"interruptible"`
	Secrets               map[string]string      `json:"secrets"`
	Artifacts             *workflow.ArtifactSpec `json:"artifacts"`
	Caches                []workflow.CacheSpec   `json:"caches"`
}

type variableDefinition struct {
	Description string   `json:"description"`
	Options     []string `json:"options"`
	Expand      *bool    `json:"expand"`
}

type command struct {
	Path    string            `json:"path"`
	Args    []string          `json:"args"`
	Dir     string            `json:"dir"`
	Env     map[string]string `json:"env"`
	Timeout string            `json:"timeout"`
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
	if doc.Version != 1 {
		return invalid("frontend.version", "workflow version must be 1", ""), nil
	}
	if len(doc.Jobs) == 0 {
		return invalid("frontend.jobs.empty", "workflow must contain at least one job", ""), nil
	}
	jobs := make([]workflow.Job, 0, len(doc.Jobs))
	for _, item := range doc.Jobs {
		if err := ctx.Err(); err != nil {
			return engine.LoadResult{}, err
		}
		var timeout time.Duration
		if item.Command.Timeout != "" {
			timeout, err = time.ParseDuration(item.Command.Timeout)
			if err != nil || timeout < 0 {
				return invalid("frontend.timeout", "timeout must be a non-negative Go duration", item.ID), nil
			}
		}
		var delay time.Duration
		if item.Delay != "" {
			delay, err = time.ParseDuration(item.Delay)
			if err != nil || delay < 0 {
				return invalid("frontend.delay", "delay must be a non-negative Go duration", item.ID), nil
			}
		}
		deps := make([]workflow.Dependency, len(item.Dependencies))
		for i, dep := range item.Dependencies {
			condition := dep.Condition
			if condition == "" {
				condition = workflow.OnSuccess
			}
			deps[i] = workflow.Dependency{JobID: dep.JobID, Condition: condition, Optional: dep.Optional}
		}
		jobs = append(jobs, workflow.Job{
			ID: item.ID, Description: item.Description, Action: workflow.Command{Path: item.Command.Path, Args: item.Command.Args,
				Dir: item.Command.Dir, Env: item.Command.Env, Timeout: timeout},
			Dependencies: deps, AllowFailure: item.AllowFailure, AllowFailureExitCodes: item.AllowFailureExitCodes,
			Manual: item.Manual, Retries: item.Retries, RetryPolicy: item.RetryPolicy, Delay: delay,
			ManualConfirmation: item.ManualConfirmation, ResourceGroup: item.ResourceGroup, Interruptible: item.Interruptible,
			Secrets: item.Secrets, Artifacts: item.Artifacts, Caches: item.Caches,
		})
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
			return engine.LoadResult{Diagnostics: validation.Diagnostics()}, nil
		}
		return engine.LoadResult{}, err
	}
	digest := sha256.Sum256(data)
	if err := ctx.Err(); err != nil {
		return engine.LoadResult{}, err
	}
	return engine.LoadResult{Workflow: wf, Sources: []engine.Source{{Identity: path, Digest: hex.EncodeToString(digest[:])}}}, nil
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
				case "caches":
					child = "cache"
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
			"interruptible", "secrets", "artifacts", "caches":
			return true
		}
	case "artifacts":
		return key == "paths" || key == "exclude" || key == "when" || key == "producers"
	case "cache":
		switch key {
		case "key", "fallback_keys", "paths", "policy", "when":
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
		case "path", "args", "dir", "env", "timeout":
			return true
		}
	case "dependency":
		return key == "job" || key == "condition" || key == "optional"
	case "env":
		return true
	}
	return false
}
