// Package gitlab loads a deliberately strict, local GitLab CI configuration
// subset and lowers it to the provider-neutral workflow model.
package gitlab

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

const (
	MaxSourceBytes  = 8 << 20
	maxIncludeFiles = 32
	maxExtendsDepth = 11
)

type Frontend struct {
	Shell string
}

func (frontend Frontend) Load(ctx context.Context, request engine.LoadRequest) (engine.LoadResult, error) {
	if err := ctx.Err(); err != nil {
		return engine.LoadResult{}, err
	}
	path := request.File
	if !filepath.IsAbs(path) {
		path = filepath.Join(request.Workspace, path)
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return engine.LoadResult{}, fmt.Errorf("resolve GitLab CI file: %w", err)
	}
	root := request.Workspace
	if root == "" {
		root = filepath.Dir(path)
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return engine.LoadResult{}, fmt.Errorf("resolve GitLab workspace: %w", err)
	}
	if resolvedRoot, resolveErr := filepath.EvalSymlinks(root); resolveErr == nil {
		root = resolvedRoot
	}

	loader := sourceLoader{
		ctx: ctx, root: root, stack: make(map[string]bool), sources: make(map[string]engine.Source),
	}
	config, err := loader.load(path)
	if err != nil {
		var unsupported *unsupportedTopLevelKeywordError
		if errors.As(err, &unsupported) {
			return invalid("gitlab.keyword.unsupported", unsupported.Error(), ""), nil
		}
		var sourceErr configError
		if errors.As(err, &sourceErr) {
			return invalid("gitlab.config.invalid", err.Error(), ""), nil
		}
		return engine.LoadResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return engine.LoadResult{}, err
	}
	shell := frontend.Shell
	if shell == "" {
		shell = "sh"
	}
	if strings.TrimSpace(shell) == "" || strings.IndexByte(shell, 0) >= 0 {
		return invalid("gitlab.shell.invalid", "shell executable must be non-empty and contain no NUL bytes", ""), nil
	}
	var metadata lowerMetadata
	jobs, diagnostics := lower(config, root, request.Variables, shell, &metadata)
	if len(diagnostics) > 0 {
		return engine.LoadResult{Diagnostics: diagnostics}, nil
	}
	if len(jobs) == 0 {
		return invalid("gitlab.jobs.empty", "configuration does not define any runnable jobs", ""), nil
	}
	graph, err := workflow.NewWithMetadata(jobs, metadata.name, metadata.variables)
	if err != nil {
		var validation *workflow.ValidationError
		if errors.As(err, &validation) {
			return engine.LoadResult{Diagnostics: validation.Diagnostics()}, nil
		}
		return engine.LoadResult{}, err
	}
	sources := make([]engine.Source, 0, len(loader.sources))
	for _, source := range loader.sources {
		sources = append(sources, source)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Identity < sources[j].Identity })
	return engine.LoadResult{Workflow: graph, Sources: sources}, nil
}

func invalid(code, message, jobID string) engine.LoadResult {
	return engine.LoadResult{Diagnostics: []workflow.Diagnostic{diagnostic(code, message, jobID)}}
}

func diagnostic(code, message, jobID string) workflow.Diagnostic {
	return workflow.Diagnostic{Severity: workflow.SeverityError, Code: code, Message: message, JobID: jobID}
}
