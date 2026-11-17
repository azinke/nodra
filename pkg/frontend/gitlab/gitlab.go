// Package gitlab loads a deliberately strict, local GitLab CI configuration
// subset and lowers it to the provider-neutral workflow model.
package gitlab

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/pathglob"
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
	if err := validateInvocationContext(request.Context); err != nil {
		return invalid("gitlab.context.invalid", err.Error(), ""), nil
	}
	variables := gitLabVariables(request.Variables, request.Context)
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
	// Load-time expansion (include, spec:inputs) sees the real root; jobs see
	// the placeholder so backends can bind each attempt's isolated workspace.
	jobVariables := variables
	if _, exists := variables["CI_PROJECT_DIR"]; !exists {
		jobVariables = make(map[string]string, len(variables)+1)
		for key, value := range variables {
			jobVariables[key] = value
		}
		jobVariables["CI_PROJECT_DIR"] = workflow.WorkspacePlaceholder
		variables["CI_PROJECT_DIR"] = root
	}
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return engine.LoadResult{}, fmt.Errorf("open GitLab workspace %q: %w", root, err)
	}
	defer rootFS.Close()

	loader := sourceLoader{
		ctx: ctx, root: root, rootFS: rootFS, variables: variables, invocation: request.Context,
		stack: make(map[string]bool), sources: make(map[string]engine.Source), origins: make(map[string]sourceMark),
		globChecks: pathglob.Budget{},
	}
	config, err := loader.load(path, request.Inputs)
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
	configValue, err := resolveReferences(config)
	if err != nil {
		return invalid("gitlab.reference.invalid", err.Error(), ""), nil
	}
	config = configValue.(map[string]any)
	shell := frontend.Shell
	if shell == "" {
		shell = "sh"
	}
	if strings.TrimSpace(shell) == "" || strings.IndexByte(shell, 0) >= 0 {
		return invalid("gitlab.shell.invalid", "shell executable must be non-empty and contain no NUL bytes", ""), nil
	}
	var metadata lowerMetadata
	jobs, diagnostics := lower(config, root, rootFS.FS(), jobVariables, request.Context, loader.repositoryIndex, &loader.globChecks, shell, &metadata)
	if len(diagnostics) > 0 {
		attachSourceMarks(diagnostics, loader.origins, path)
		return engine.LoadResult{Diagnostics: diagnostics}, nil
	}
	warnings := metadata.warnings
	attachSourceMarks(warnings, loader.origins, path)
	if len(jobs) == 0 {
		return invalid("gitlab.jobs.empty", "configuration does not define any runnable jobs", ""), nil
	}
	graph, err := workflow.NewWithPolicies(jobs, metadata.name, metadata.variables, metadata.policies)
	if err != nil {
		var validation *workflow.ValidationError
		if errors.As(err, &validation) {
			diagnostics := validation.Diagnostics()
			attachSourceMarks(diagnostics, loader.origins, path)
			return engine.LoadResult{Diagnostics: append(warnings, diagnostics...)}, nil
		}
		return engine.LoadResult{}, err
	}
	sources := make([]engine.Source, 0, len(loader.sources))
	for _, source := range loader.sources {
		sources = append(sources, source)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Identity < sources[j].Identity })
	return engine.LoadResult{Workflow: graph, Diagnostics: warnings, Sources: sources}, nil
}

func attachSourceMarks(diagnostics []workflow.Diagnostic, origins map[string]sourceMark, root string) {
	for index := range diagnostics {
		diagnostic := &diagnostics[index]
		key := diagnostic.JobID
		if key == "" {
			switch {
			case strings.HasPrefix(diagnostic.Code, "gitlab.workflow"):
				key = "workflow"
			case strings.HasPrefix(diagnostic.Code, "gitlab.stages"):
				key = "stages"
			case strings.HasPrefix(diagnostic.Code, "gitlab.variables"):
				key = "variables"
			case strings.HasPrefix(diagnostic.Code, "gitlab.default"):
				key = "default"
			case strings.HasPrefix(diagnostic.Code, "gitlab.schema"):
				key = "$schema"
			}
		}
		mark, exists := origins[key]
		if !exists {
			diagnostic.Source = root
			diagnostic.Line = 1
			continue
		}
		diagnostic.Source = mark.file
		diagnostic.Line = mark.line
		diagnostic.Column = mark.column
	}
}

func gitLabVariables(supplied map[string]string, invocation engine.InvocationContext) map[string]string {
	variables := make(map[string]string, len(supplied)+2)
	for key, value := range supplied {
		variables[key] = value
	}
	if invocation.Ref != "" {
		if _, exists := variables["CI_COMMIT_REF_NAME"]; !exists {
			variables["CI_COMMIT_REF_NAME"] = invocation.Ref
		}
	}
	if invocation.Event != "" {
		if _, exists := variables["CI_PIPELINE_SOURCE"]; !exists {
			variables["CI_PIPELINE_SOURCE"] = invocation.Event
		}
	}
	return variables
}

func validateInvocationContext(invocation engine.InvocationContext) error {
	if len(invocation.Ref) > 1024 || len(invocation.Event) > 128 ||
		strings.IndexByte(invocation.Ref, 0) >= 0 || strings.IndexByte(invocation.Event, 0) >= 0 {
		return errors.New("ref and event context must be NUL-free and within their size limits")
	}
	if len(invocation.ChangedPaths) > maxRepositoryEntries || len(invocation.ChangesByRef) > 100 {
		return errors.New("diff context exceeds its path or ref limit")
	}
	total := 0
	for _, path := range invocation.ChangedPaths {
		if err := validateChangedPath(path); err != nil {
			return err
		}
		total += len(path)
	}
	for ref, paths := range invocation.ChangesByRef {
		if ref == "" || len(ref) > 1024 || strings.IndexByte(ref, 0) >= 0 || len(paths) > maxRepositoryEntries {
			return errors.New("compare_to diff context contains an invalid ref or too many paths")
		}
		for _, path := range paths {
			if err := validateChangedPath(path); err != nil {
				return err
			}
			total += len(path)
		}
	}
	if total > MaxSourceBytes {
		return errors.New("diff context exceeds 8 MiB")
	}
	return nil
}

func validateChangedPath(value string) error {
	if value == "" || len(value) > 4096 || strings.IndexByte(value, 0) >= 0 ||
		strings.HasPrefix(filepathToSlash(value), "/") {
		return fmt.Errorf("changed path %q must be relative, non-empty, NUL-free, and at most 4096 bytes", value)
	}
	for _, part := range strings.Split(filepathToSlash(value), "/") {
		if part == ".." {
			return fmt.Errorf("changed path %q escapes the workspace", value)
		}
	}
	return nil
}

func invalid(code, message, jobID string) engine.LoadResult {
	return engine.LoadResult{Diagnostics: []workflow.Diagnostic{diagnostic(code, message, jobID)}}
}

func diagnostic(code, message, jobID string) workflow.Diagnostic {
	return workflow.Diagnostic{Severity: workflow.SeverityError, Code: code, Message: message, JobID: jobID}
}

func warning(code, message, jobID string) workflow.Diagnostic {
	return workflow.Diagnostic{Severity: workflow.SeverityWarning, Code: code, Message: message, JobID: jobID}
}
