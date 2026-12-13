package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

// VariableProvider resolves private, job-scoped variables at attempt time.
// Implementations must be safe for concurrent lookups. Values are delivered
// only to the designated job and are excluded from plans and run snapshots.
type VariableProvider interface {
	Variables(context.Context, VariableRequest) (map[string]RuntimeVariable, error)
}

type VariableRequest struct {
	JobID       string
	Environment string
}

type RuntimeVariable struct {
	Value  secret.Value
	File   bool
	Expand bool
}

func (e *engine) runtimeVariables(ctx context.Context, job workflow.Job) (map[string]RuntimeVariable, error) {
	request := VariableRequest{JobID: job.ID}
	if job.Environment != nil {
		request.Environment = job.Environment.Name
	}
	bindings, err := e.variables.Variables(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("resolve runtime variables for job %q: %w", job.ID, err)
	}
	return bindings, nil
}

func (e *engine) attemptVariables(job *workflow.Job, values map[string]secret.Value, bindings map[string]RuntimeVariable, registry *redactions) error {
	if len(bindings) > 10000 {
		return errors.New("too many runtime variables")
	}
	configured := make(map[string]bool, len(values))
	for name := range values {
		configured[strings.ToUpper(name)] = true
	}
	seen := make(map[string]bool, len(bindings))
	var redact [][]byte
	resolved := make(map[string]string, len(bindings))
	totalBytes := 0
	for name, variable := range bindings {
		if !secret.ValidEnvName(name) {
			return errors.New("invalid runtime variable name")
		}
		canonical := strings.ToUpper(name)
		if configured[canonical] || e.variableOverrides[canonical] {
			continue
		}
		if seen[canonical] {
			return errors.New("runtime variable names must be case-insensitively unique")
		}
		seen[canonical] = true
		visiting := make(map[string]bool)
		content, err := expandRuntimeVariable(name, bindings, job.Action.Env, e.variableOverrides, visiting, resolved)
		if err != nil {
			return err
		}
		totalBytes += len(content)
		if totalBytes > 8<<20 {
			return errors.New("runtime variables exceed total size budget")
		}
		if !variable.File && strings.ContainsRune(content, 0) {
			return fmt.Errorf("runtime variable %q contains NUL", name)
		}
		value := variable.Value
		if variable.Expand {
			value = secret.Value{}
			if content != "" {
				value, err = secret.NewValue([]byte(content))
				if err != nil {
					return err
				}
			}
		}
		if content != "" {
			redact = append(redact, []byte(content))
		}
		values[name] = value
		if variable.File {
			job.SecretFiles = append(job.SecretFiles, name)
		}
	}
	registry.addMany(redact)
	return nil
}

func environmentSecrets(values map[string]secret.Value, files []string) map[string]secret.Value {
	if len(files) == 0 {
		return values
	}
	result := make(map[string]secret.Value, len(values))
	for name, value := range values {
		result[name] = value
	}
	for _, name := range files {
		delete(result, name)
	}
	return result
}

func expandRuntimeVariable(name string, bindings map[string]RuntimeVariable, environment map[string]string, overrides map[string]bool, visiting map[string]bool, resolved map[string]string) (string, error) {
	if value, exists := resolved[name]; exists {
		return value, nil
	}
	if visiting[name] || len(visiting) >= 16 {
		return "", fmt.Errorf("cyclic or deep expansion for runtime variable %q", name)
	}
	variable, exists := bindings[name]
	if !exists || overrides[strings.ToUpper(name)] {
		return environment[name], nil
	}
	raw := string(variable.Value.Reveal())
	if len(raw) > 10000 {
		return "", fmt.Errorf("runtime variable %q exceeds size limit", name)
	}
	if !variable.Expand {
		resolved[name] = raw
		return raw, nil
	}
	visiting[name] = true
	defer delete(visiting, name)
	var expandErr error
	size := len(raw)
	value := os.Expand(raw, func(key string) string {
		if expandErr != nil {
			return ""
		}
		if bindings[key].File && !overrides[strings.ToUpper(key)] {
			expandErr = fmt.Errorf("runtime variable %q references a file variable", name)
			return ""
		}
		replacement, err := expandRuntimeVariable(key, bindings, environment, overrides, visiting, resolved)
		size += len(replacement)
		if err != nil {
			expandErr = err
		} else if size > 20000 {
			expandErr = fmt.Errorf("runtime variable %q exceeds expansion limit", name)
		}
		return replacement
	})
	if expandErr == nil {
		resolved[name] = value
	}
	return value, expandErr
}
