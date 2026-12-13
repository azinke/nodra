package gitlab

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/pathglob"
	"github.com/azinke/nodra/pkg/workflow"
)

type deferredChild struct {
	spec               triggerDefinition
	trigger            string
	origin             string
	root               string
	shell              string
	depth              int
	variables          map[string]string
	predefined         map[string]string
	invocation         engine.InvocationContext
	frames             []*pipelineFrame
	contexts           map[string]sourceContext
	projects           map[string]ProjectWorkspace
	history            GitHistory
	remoteWorkspace    bool
	resolver           SourceResolver
	offline            bool
	maxInputs          int
	maxExtendsDepth    int
	maxSourceFiles     int
	allowDuplicateKeys bool
	jobInputs          map[string]map[string]any
	localPublish       string
}

type childLoader struct {
	mu        sync.Mutex
	compileMu sync.Mutex
	entries   map[string]deferredChild
	filesRead int
	bytesRead int64
	children  int
}

func newChildLoader() *childLoader {
	return &childLoader{entries: make(map[string]deferredChild)}
}

func childSourceArtifacts(includes []any) []workflow.SourceArtifact {
	var files []workflow.SourceArtifact
	for _, raw := range includes {
		entry := configMap(raw)
		if file, ok := entry["artifact"].(string); ok {
			files = append(files, workflow.SourceArtifact{JobID: entry["job"].(string), Path: file})
		}
	}
	return files
}

func (loader *childLoader) register(compiler *pipelineCompiler, trigger string, spec triggerDefinition, variables map[string]string, invocation engine.InvocationContext, origin string, files []workflow.SourceArtifact) workflow.ChildSource {
	loader.mu.Lock()
	defer loader.mu.Unlock()
	identity := fmt.Sprintf("gitlab-child:%d", len(loader.entries)+1)
	contexts := make(map[string]sourceContext, len(compiler.loader.contexts))
	for key, value := range compiler.loader.contexts {
		contexts[key] = value
	}
	loader.entries[identity] = deferredChild{
		spec: spec, trigger: trigger, origin: origin, root: compiler.root,
		shell: compiler.shell, depth: compiler.depth + 1,
		variables: cloneStringMap(variables), predefined: cloneStringMap(compiler.predefined),
		invocation: invocation, frames: append([]*pipelineFrame(nil), compiler.frames...),
		contexts: contexts, projects: compiler.projects, history: compiler.history, remoteWorkspace: compiler.remoteWorkspace,
		resolver: compiler.loader.resolver, offline: compiler.loader.offline, jobInputs: compiler.jobInputs,
		maxInputs: compiler.loader.inputLimit(), maxSourceFiles: compiler.loader.sourceFileLimit(),
		maxExtendsDepth:    compiler.maxExtendsDepth,
		allowDuplicateKeys: compiler.loader.allowDuplicateKeys, localPublish: compiler.localPublish,
	}
	return workflow.ChildSource{Identity: identity, Artifacts: files}
}

func cloneStringMap(values map[string]string) map[string]string {
	result := make(map[string]string, len(values))
	for name, value := range values {
		result[name] = value
	}
	return result
}

func (loader *childLoader) LoadChild(ctx context.Context, source workflow.ChildSource, runID string, files []engine.ChildSourceFile) (engine.LoadResult, error) {
	loader.compileMu.Lock()
	defer loader.compileMu.Unlock()
	loader.mu.Lock()
	entry, exists := loader.entries[source.Identity]
	loader.mu.Unlock()
	if !exists {
		return engine.LoadResult{}, errors.New("unknown deferred GitLab child source")
	}
	if !workflow.ValidRunID(runID) {
		return engine.LoadResult{}, errors.New("dynamic child requires a valid run identity")
	}
	if loader.children >= maxChildPipelines || entry.depth > maxChildDepth {
		return engine.LoadResult{}, errors.New("dynamic child pipelines exceed execution limits")
	}
	root, err := os.OpenRoot(entry.root)
	if err != nil {
		return engine.LoadResult{}, err
	}
	defer root.Close()
	variables := cloneStringMap(entry.variables)
	if current := variables["CI_PIPELINE_ID"]; current == "" || workflow.ValidRunID(current) {
		variables["CI_PIPELINE_ID"] = runID
	}
	loadVariables := withPipelineDefaults(gitLabVariables(variables, entry.invocation), entry.predefined)
	loadVariables["CI_PROJECT_DIR"] = entry.root
	sources := &sourceLoader{
		ctx: ctx, root: entry.root, rootFS: root, variables: loadVariables, invocation: entry.invocation,
		filesRead: loader.filesRead, bytesRead: loader.bytesRead, stack: make(map[string]bool),
		sources: make(map[string]engine.Source), origins: make(map[string]sourceMark),
		contexts: entry.contexts, resolver: entry.resolver, offline: entry.offline,
		maxInputs: entry.maxInputs, maxSourceFiles: entry.maxSourceFiles,
		allowDuplicateKeys: entry.allowDuplicateKeys, globChecks: pathglob.Budget{},
	}
	defer func() {
		loader.filesRead, loader.bytesRead = sources.filesRead, sources.bytesRead
	}()
	config := make(map[string]any)
	marks := &sourceTree{}
	fileIndex := 0
	for _, raw := range entry.spec.Includes {
		include := configMap(raw)
		var child map[string]any
		if name, artifact := include["artifact"].(string); artifact {
			if fileIndex >= len(files) || files[fileIndex].Source.Path != name || files[fileIndex].Source.JobID != include["job"] {
				return engine.LoadResult{}, errors.New("dynamic child source files do not match the declared artifacts")
			}
			inputs := configMap(include["inputs"])
			identity := fmt.Sprintf("artifact:%s:%s:%s", runID, files[fileIndex].Source.JobID, name)
			child, err = sources.loadData(identity, files[fileIndex].Data, inputs, nil, false)
			fileIndex++
		} else {
			child, err = sources.loadPipelineIncludes([]any{raw}, entry.origin)
		}
		if err != nil {
			return engine.LoadResult{}, fmt.Errorf("load dynamic child configuration: %w", err)
		}
		deepMergeWithMarks(config, child, marks, sources.sourceTree)
	}
	if fileIndex != len(files) {
		return engine.LoadResult{}, errors.New("unexpected dynamic child source files")
	}
	sources.sourceTree = marks
	sources.origins = sourceTreeMarks(marks)
	frames := make([]*pipelineFrame, len(entry.frames))
	for index, frame := range entry.frames {
		copy := *frame
		copy.references = append([]upstreamReference(nil), frame.references...)
		frames[index] = &copy
	}
	compiler := pipelineCompiler{
		maxExtendsDepth: entry.maxExtendsDepth,
		loader:          sources, files: root.FS(), root: entry.root, shell: entry.shell,
		active: make(map[string]bool), depth: entry.depth, children: loader.children + 1,
		pipelineIDs: true, generatedIDs: map[string]bool{runID: true},
		predefined: entry.predefined, frames: frames, projects: entry.projects,
		history: entry.history, remoteWorkspace: entry.remoteWorkspace, deferred: loader, jobInputs: entry.jobInputs,
		localPublish: entry.localPublish,
	}
	if compiler.history != nil && !compiler.remoteWorkspace {
		compiler.files = historyFileSystem{FS: compiler.files, ctx: ctx, root: entry.root, history: compiler.history}
	}
	jobVariables := gitLabVariables(variables, entry.invocation)
	jobVariables["CI_PROJECT_DIR"] = workflow.WorkspacePlaceholder
	frame := &pipelineFrame{runID: runID, pipelineID: jobVariables["CI_PIPELINE_ID"], trigger: entry.trigger}
	graph, diagnostics, err := compiler.compile(config, jobVariables, entry.invocation, entry.origin, frame)
	loader.children = compiler.children
	diagnostics = append(diagnostics, compiler.diagnostics...)
	for _, ancestor := range frames {
		diagnostics = append(diagnostics, ancestor.checkReferences(ancestor.jobs, ancestor.baseIDs)...)
	}
	if err != nil {
		return engine.LoadResult{}, err
	}
	resolved := make([]engine.Source, 0, len(sources.sources))
	for _, item := range sources.sources {
		resolved = append(resolved, item)
	}
	return engine.LoadResult{Workflow: graph, Diagnostics: diagnostics, Sources: resolved, ChildLoader: loader}, nil
}

func checkChildSources(jobs []workflow.Job) []workflow.Diagnostic {
	byID := make(map[string]workflow.Job, len(jobs))
	for _, job := range jobs {
		byID[job.ID] = job
	}
	var diagnostics []workflow.Diagnostic
	for _, job := range jobs {
		if job.Trigger == nil || job.Trigger.Source == nil {
			continue
		}
		for _, source := range job.Trigger.Source.Artifacts {
			producer, exists := byID[source.JobID]
			if !exists || producer.Artifacts == nil {
				diagnostics = append(diagnostics, diagnostic("gitlab.trigger.source", fmt.Sprintf("child source producer %q must exist and declare artifacts", source.JobID), job.ID))
			} else if !dependsOn(byID, job.ID, source.JobID) {
				diagnostics = append(diagnostics, diagnostic("gitlab.trigger.order", fmt.Sprintf("child source producer %q must finish before the trigger; add needs or use an earlier stage", source.JobID), job.ID))
			}
		}
	}
	return diagnostics
}
