// Package gitlab loads a deliberately strict, local GitLab CI configuration
// subset and lowers it to the provider-neutral workflow model.
package gitlab

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/pathglob"
	"github.com/azinke/nodra/pkg/workflow"
)

const (
	MaxSourceBytes = 8 << 20
	// DefaultMaxSourceFiles is the shared source-file budget for a pipeline tree.
	DefaultMaxSourceFiles = 512
	// DefaultMaxExtendsDepth is the maximum number of inheritance links per job.
	DefaultMaxExtendsDepth = 32
)

type Frontend struct {
	// Shell overrides the default host and image shell selection.
	Shell string
	// MaxInputs sets the maximum number of entries in GitLab input mappings.
	// Values below 1 use the default limit.
	MaxInputs int
	// MaxExtendsDepth limits inheritance links per job.
	// Values below 1 use the default limit.
	MaxExtendsDepth int
	// MaxSourceFiles limits source loads across the pipeline and its children.
	// Values below 1 use the default limit.
	MaxSourceFiles int
	// AllowDuplicateKeys makes the last explicit YAML mapping entry win.
	AllowDuplicateKeys bool
	Resolver           SourceResolver
	Projects           map[string]ProjectWorkspace
	CheckoutProject    ProjectCheckout
	// LocalPublish selects an explicitly provisioned loopback publication API.
	LocalPublish string
	// GitHistory reads the latest commits touching paths in the actual source
	// checkout. It must not depend on an isolated attempt workspace.
	GitHistory GitHistory
}

// GitHistory returns latest commit SHAs for existing source files matching the
// requested paths or patterns, omitting files without commits. Its root is the
// actual source checkout, not an execution snapshot.
type GitHistory func(context.Context, string, []string) ([]string, error)

type historyFileSystem struct {
	fs.FS
	ctx     context.Context
	root    string
	history GitHistory
}

func (files historyFileSystem) cacheFileCommits(paths []string) ([]string, error) {
	return files.history(files.ctx, files.root, paths)
}

func (frontend Frontend) Load(ctx context.Context, request engine.LoadRequest) (engine.LoadResult, error) {
	return frontend.load(ctx, request, nil)
}

func (frontend Frontend) load(ctx context.Context, request engine.LoadRequest, checkRootSource func([]byte) error) (engine.LoadResult, error) {
	if err := ctx.Err(); err != nil {
		return engine.LoadResult{}, err
	}
	if err := validateInvocationContext(request.Context); err != nil {
		return invalid("gitlab.context.invalid", err.Error(), ""), nil
	}
	if request.RunID != "" && !workflow.ValidRunID(request.RunID) {
		return invalid("gitlab.context.invalid", "run ID must be 32 lowercase hexadecimal characters", ""), nil
	}
	variables := gitLabVariables(request.Variables, request.Context)
	generatedIDs := make(map[string]bool)
	if _, exists := variables["CI_PIPELINE_ID"]; !exists && request.RunID != "" {
		variables["CI_PIPELINE_ID"] = request.RunID
		generatedIDs[request.RunID] = true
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

	resolver := frontend.Resolver
	if sessions, ok := resolver.(SessionSourceResolver); ok {
		resolver = sessions.NewSession()
	}
	predefined := cloneStringMap(request.Predefined)
	if _, exists := predefined["CI_CONFIG_PATH"]; !exists {
		if name := configPath(root, path); name != "" {
			predefined["CI_CONFIG_PATH"] = name
		}
	}
	if http, ok := resolver.(*HTTPSourceResolver); ok {
		predefined = serverDefaults(http.endpoint, predefined)
	}
	includeVariables := withPipelineDefaults(variables, predefined)
	loader := sourceLoader{
		ctx: ctx, root: root, rootFS: rootFS, variables: includeVariables, invocation: request.Context,
		stack: make(map[string]bool), sources: make(map[string]engine.Source), origins: make(map[string]sourceMark),
		globChecks: pathglob.Budget{}, resolver: resolver, offline: request.Offline,
		contexts: make(map[string]sourceContext), maxInputs: frontend.inputLimit(), maxSourceFiles: frontend.MaxSourceFiles,
		allowDuplicateKeys: frontend.AllowDuplicateKeys,
	}
	resolved, data, err := loader.readLocalSource(path)
	var config map[string]any
	if err == nil {
		if checkRootSource != nil {
			if err := checkRootSource(data); err != nil {
				return engine.LoadResult{}, err
			}
		}
		config, err = loader.loadData(resolved, data, orderedProvidedInputs(request.Inputs, request.InputYAML), nil, false)
	}
	if err != nil {
		code := "gitlab.config.invalid"
		var unsupported *unsupportedTopLevelKeywordError
		if errors.As(err, &unsupported) {
			code = "gitlab.keyword.unsupported"
		} else {
			var configErr configError
			if !errors.As(err, &configErr) {
				return engine.LoadResult{}, err
			}
		}
		item := diagnosticFromError(code, err, "")
		if unsupported != nil {
			item.Message = unsupported.Error()
		}
		return engine.LoadResult{Diagnostics: []workflow.Diagnostic{item}}, nil
	}
	if err := ctx.Err(); err != nil {
		return engine.LoadResult{}, err
	}
	if request.Merged {
		content, err := mergedSource(config)
		if err != nil {
			return engine.LoadResult{Diagnostics: []workflow.Diagnostic{diagnosticFromError("gitlab.merged.invalid", err, "")}}, nil
		}
		return engine.LoadResult{
			Merged:  &engine.MergedConfiguration{MediaType: "application/yaml", Content: content},
			Sources: loader.sourceManifest(),
		}, nil
	}
	shell := frontend.Shell
	if shell != "" && (strings.TrimSpace(shell) == "" || strings.IndexByte(shell, 0) >= 0) {
		return invalid("gitlab.shell.invalid", "shell executable must be non-empty and contain no NUL bytes", ""), nil
	}
	var files fs.FS = rootFS.FS()
	if frontend.GitHistory != nil {
		files = historyFileSystem{FS: files, ctx: ctx, root: root, history: frontend.GitHistory}
	}
	compiler := pipelineCompiler{
		explain:         request.Explain,
		maxExtendsDepth: frontend.extendsLimit(),
		loader:          &loader, files: files, shell: shell, root: root,
		active: make(map[string]bool), pipelineIDs: request.RunID != "", generatedIDs: generatedIDs,
		predefined:   predefined,
		localPublish: frontend.LocalPublish,
		projects:     frontend.Projects, history: frontend.GitHistory, checkoutProject: frontend.CheckoutProject,
		deferred: newChildLoader(), jobInputs: request.JobInputs,
	}
	frame := &pipelineFrame{runID: request.RunID, pipelineID: variables["CI_PIPELINE_ID"]}
	graph, diagnostics, err := compiler.compile(config, jobVariables, request.Context, path, frame)
	diagnostics = append(diagnostics, compiler.diagnostics...)
	if err != nil {
		return engine.LoadResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return engine.LoadResult{}, err
	}
	if hasDiagnosticErrors(diagnostics) {
		return engine.LoadResult{Diagnostics: diagnostics, Explanations: compiler.explanations}, nil
	}
	compiler.deferred.filesRead, compiler.deferred.bytesRead = loader.filesRead, loader.bytesRead
	compiler.deferred.children = compiler.children
	return engine.LoadResult{Workflow: graph, Diagnostics: diagnostics, Sources: loader.sourceManifest(), ChildLoader: compiler.deferred, Explanations: compiler.explanations}, nil
}

// configPath returns the slash-separated configuration path relative to the
// project root, or nothing when the file lies outside it.
func configPath(root, path string) string {
	directory, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return ""
	}
	relative, err := filepath.Rel(root, filepath.Join(directory, filepath.Base(path)))
	if err != nil || !filepath.IsLocal(relative) {
		return ""
	}
	return filepath.ToSlash(relative)
}

func (frontend Frontend) extendsLimit() int {
	if frontend.MaxExtendsDepth < 1 {
		return DefaultMaxExtendsDepth
	}
	return frontend.MaxExtendsDepth
}

func (frontend Frontend) inputLimit() int {
	if frontend.MaxInputs < 1 {
		return defaultMaxInputs
	}
	return frontend.MaxInputs
}

func (loader *sourceLoader) sourceManifest() []engine.Source {
	sources := make([]engine.Source, 0, len(loader.sources))
	for _, source := range loader.sources {
		sources = append(sources, source)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Identity < sources[j].Identity })
	return sources
}

func attachSourceMarks(diagnostics []workflow.Diagnostic, origins map[string]sourceMark, root string, unlocated map[string]bool) {
	for index := range diagnostics {
		diagnostic := &diagnostics[index]
		if diagnostic.Source != "" || unlocated[diagnosticLocationKey(*diagnostic)] {
			continue
		}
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
			case strings.HasPrefix(diagnostic.Code, "gitlab.services"):
				key = "services"
			case strings.HasPrefix(diagnostic.Code, "gitlab.schema"):
				key = "$schema"
			}
		}
		mark, exists := origins[key]
		if !exists {
			diagnostic.Source = root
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

func diagnosticFromError(code string, err error, jobID string) workflow.Diagnostic {
	result := diagnostic(code, err.Error(), jobID)
	var located *sourceError
	if errors.As(err, &located) {
		result.Source, result.Line, result.Column = located.mark.file, located.mark.line, located.mark.column
	}
	return result
}

func warning(code, message, jobID string) workflow.Diagnostic {
	return workflow.Diagnostic{Severity: workflow.SeverityWarning, Code: code, Message: message, JobID: jobID}
}
