package engine

import (
	"context"
	"errors"

	"github.com/azinke/nodra/pkg/workflow"
)

// ErrWorkspaceBusy is wrapped by backends that cannot confirm that nothing
// still writes to an attempt workspace, such as a container that could not be
// removed. The engine then leaves the workspace for pruning instead of
// releasing it.
var ErrWorkspaceBusy = errors.New("workspace may still be in use")

// WorkspaceProvider creates an isolated working tree for every job attempt.
// Implementations must be safe for concurrent use.
type WorkspaceProvider interface {
	// Prepare returns a fresh workspace owned exclusively by the attempt.
	Prepare(ctx context.Context, identity JobIdentity) (Workspace, error)
	// Finish releases run-scoped resources once every attempt is released.
	Finish(ctx context.Context, runID string) error
}

// Workspace is an attempt-owned directory.
type Workspace interface {
	// Path is the absolute host path of the workspace root.
	Path() string
	// Release removes the workspace. A failed attempt may be kept for
	// inspection by provider policy, which is reported through kept.
	Release(ctx context.Context, failed bool) (kept bool, err error)
}

// WorkspaceExecutionPreparer prepares an isolated workspace for job commands
// after sources or other inputs have been materialized.
type WorkspaceExecutionPreparer interface {
	PrepareExecution(ctx context.Context) error
}

// ContainerRuntimeRecorder is an optional Workspace capability for safely
// pruning containers after an interrupted run.
type ContainerRuntimeRecorder interface {
	RecordContainerRuntime(runtime ContainerRuntime) error
}

// ContainerRuntime identifies a runtime and its non-secret client context.
type ContainerRuntime struct {
	Path           string            `json:"path"`
	Environment    map[string]string `json:"environment,omitempty"`
	ContextUnknown bool              `json:"context_unknown,omitempty"`
}

// ErrExecutionNotStarted indicates that a backend failed before starting any
// job process or container, so an acquired runner reservation can be released.
var ErrExecutionNotStarted = errors.New("backend execution did not start")

// ErrEntriesSkipped is wrapped by file stores that completed a publication or
// cache save without some selected entries, such as unsafe symbolic links. The
// engine reports the error as a warning and keeps the result.
var ErrEntriesSkipped = errors.New("some entries were skipped")

// FileStore keeps job artifacts and caches between attempt workspaces. The
// engine decides which files move when; implementations only store them.
// Implementations must be safe for concurrent use.
type FileStore interface {
	// RestoreArtifacts extracts the artifacts producer published into root.
	RestoreArtifacts(ctx context.Context, producer JobIdentity, root string) error
	// PublishArtifacts publishes the files of spec under root as the
	// artifacts of identity, and reports false when no file was selected.
	PublishArtifacts(ctx context.Context, identity JobIdentity, spec workflow.ArtifactSpec, root string) (bool, error)
	// RestoreCache extracts the cache saved under key into root, and reports
	// false when there is none.
	RestoreCache(ctx context.Context, key, root string) (bool, error)
	// SaveCache saves the files of spec under root as the cache of spec.Key.
	SaveCache(ctx context.Context, spec workflow.CacheSpec, root string) error
}

// ProjectArtifactRestorer supplies artifact archives for explicitly configured
// projects. Implementations must be safe for concurrent use and keep writes
// inside the attempt workspace passed as root.
type ProjectArtifactRestorer interface {
	RestoreProjectArtifacts(ctx context.Context, source workflow.ProjectArtifact, root string) error
}

// ProjectArtifactVariablesRestorer optionally supplies dotenv variables along
// with the restored files. It may restore reports even when the source has no
// archive. The engine applies these variables only to the consuming job.
type ProjectArtifactVariablesRestorer interface {
	ProjectArtifactRestorer
	RestoreProjectArtifactsWithVariables(ctx context.Context, source workflow.ProjectArtifact, root string) (map[string]string, error)
}

// PagesPublisher is an optional FileStore capability. It deploys the Pages
// site of a succeeded attempt from the artifacts that attempt published,
// replacing the previous deployment with the same path prefix.
type PagesPublisher interface {
	PublishPages(ctx context.Context, identity JobIdentity, pages workflow.Pages) error
}
