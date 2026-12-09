package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/azinke/nodra/pkg/workflow"
)

const MaxChildSourceBytes = 8 << 20

type ChildSourceFile struct {
	Source workflow.SourceArtifact
	Data   []byte
}

// ChildLoader compiles declared sources only after their producers finish.
// It owns frontend syntax; the engine owns artifact access and execution.
type ChildLoader interface {
	LoadChild(context.Context, workflow.ChildSource, string, []ChildSourceFile) (LoadResult, error)
}

// ArtifactReader reads one exact published file, enforcing the byte limit.
type ArtifactReader interface {
	ReadArtifact(context.Context, JobIdentity, string, int64) ([]byte, error)
}

type ChildWorkspace struct {
	Identity          string
	Scope             string
	CoordinationScope string
	Supersession      SupersessionContext
	Workspaces        WorkspaceProvider
	Sources           SourcePreparer
	Files             FileStore
}

func cloneChildWorkspaces(bindings map[string]ChildWorkspace) map[string]ChildWorkspace {
	result := make(map[string]ChildWorkspace, len(bindings))
	for name, binding := range bindings {
		result[name] = binding
	}
	return result
}

func (e *engine) childEngine(binding string) (*engine, error) {
	if binding == "" {
		return e, nil
	}
	workspace, exists := e.childWorkspaces[binding]
	if !exists || workspace.Workspaces == nil {
		return nil, fmt.Errorf("child workspace %q is not configured for isolated execution", binding)
	}
	// Runner admission and output remain shared; only file/source lifecycle
	// changes to the controller's explicitly authorized project.
	child := &engine{
		pipelineStatuses: e.pipelineStatuses,
		runnerNames:      e.runnerNames, runners: e.runners, fallbackBackend: e.fallbackBackend, allocator: e.allocator,
		runnerWake: e.runnerWake, sources: workspace.Sources, deployments: e.deployments,
		backends: e.backends, events: e.events, output: e.output, secrets: e.secrets,
		variables: e.crossProjectVariables, crossProjectVariables: e.crossProjectVariables,
		childLoader: e.childLoader, childWorkspaces: e.childWorkspaces,
		artifactScope: workspace.Scope,
		files: &fileTransfer{
			workspaces: workspace.Workspaces, sources: workspace.Sources, files: workspace.Files,
			projectArtifacts: e.files.projectArtifacts, pages: e.files.pages,
		},
	}
	// Unpooled runner reservations must use the original engine's mutex too.
	child.runnerParent = e
	return child, nil
}

func (e *engine) loadChildPlan(ctx context.Context, planned PlannedJob, runID string, options RunOptions) (*Plan, error) {
	if planned.job.Trigger.Source == nil {
		return planned.child, nil
	}
	if e.childLoader == nil {
		return nil, errors.New("deferred child workflow requires a child loader")
	}
	reader, ok := e.files.files.(ArtifactReader)
	if !ok {
		return nil, errors.New("deferred child workflow requires an artifact-reading file store")
	}
	source := *planned.job.Trigger.Source
	var files []ChildSourceFile
	remaining := int64(MaxChildSourceBytes)
	for _, file := range source.Artifacts {
		parent := options.upstream[options.RunID]
		state, exists := parent[file.JobID]
		if !exists || (state.status != StatusSuccess && state.status != StatusReused) || state.artifact.Attempt == 0 {
			return nil, fmt.Errorf("child source producer %q must succeed and publish artifacts", file.JobID)
		}
		data, err := reader.ReadArtifact(ctx, state.artifact, file.Path, remaining)
		if err != nil {
			return nil, fmt.Errorf("read child source %q from %q: %w", file.Path, file.JobID, err)
		}
		remaining -= int64(len(data))
		if remaining < 0 {
			return nil, errors.New("child source exceeds 8 MiB")
		}
		files = append(files, ChildSourceFile{Source: file, Data: data})
	}
	loaded, err := e.childLoader.LoadChild(ctx, source, runID, files)
	if err != nil {
		return nil, fmt.Errorf("load child workflow: %w", err)
	}
	for _, item := range loaded.Diagnostics {
		if item.Severity == workflow.SeverityError {
			return nil, fmt.Errorf("invalid child workflow: %s", item.Message)
		}
	}
	childEngine, err := e.childEngine(planned.job.Trigger.Workspace)
	if err != nil {
		return nil, err
	}
	result, err := childEngine.Plan(ctx, planned.childRequest.withWorkflow(loaded.Workflow))
	if err != nil {
		return nil, err
	}
	for _, item := range result.Diagnostics {
		if item.Severity == workflow.SeverityError {
			return nil, fmt.Errorf("invalid child plan: %s", item.Message)
		}
	}
	options.root.mu.Lock()
	if options.root.runIDs[runID] && planned.job.Trigger.RunID == "" {
		options.root.mu.Unlock()
		return nil, errors.New("dynamic child reuses a run identity")
	}
	options.root.runIDs[runID] = true
	err = checkTriggerRunIDs(result.Plan, options.root.runIDs)
	options.root.mu.Unlock()
	if err != nil {
		return nil, err
	}
	result.Plan.diagnostics = append(append([]workflow.Diagnostic(nil), loaded.Diagnostics...), result.Diagnostics...)
	return result.Plan, nil
}

func (request PlanRequest) withWorkflow(model workflow.Workflow) PlanRequest {
	request.Workflow = model
	return request
}
