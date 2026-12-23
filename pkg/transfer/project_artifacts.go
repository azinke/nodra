package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/pathglob"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/workflow"
)

const projectArtifactKind = "projectartifacts"
const projectArtifactRetention = 24 * time.Hour
const maxProjectArtifactMetadata = 64 << 10

// RecordedProjectArtifacts captures or replays an invocation's external inputs.
// The record identity includes the selected run and workspace scope. Replay
// never resolves a ref or calls an external provider.
type RecordedProjectArtifacts struct {
	store    storage.ExpiringStore
	scope    string
	runID    string
	limits   artifact.Limits
	provider engine.ProjectArtifactRestorer
	mu       sync.Mutex
	pending  map[string]*projectArtifactCapture
}

type projectArtifactCapture struct {
	done     chan struct{}
	artifact projectArtifactSnapshot
	err      error
}

type projectArtifactSnapshot struct {
	Version   int               `json:"version"`
	Files     string            `json:"files,omitempty"`
	Variables map[string]string `json:"variables,omitempty"`
}

// RecordProjectArtifacts records successful restores from provider under runID.
// Repeated consumers in the invocation restore the same recorded files and report.
func RecordProjectArtifacts(store storage.ExpiringStore, scope, runID string, limits artifact.Limits, provider engine.ProjectArtifactRestorer) (*RecordedProjectArtifacts, error) {
	if provider == nil {
		return nil, errors.New("recording project artifacts requires a source provider")
	}
	recorder, err := ReplayProjectArtifacts(store, scope, runID, limits)
	if err != nil {
		return nil, err
	}
	recorder.provider = provider
	recorder.pending = make(map[string]*projectArtifactCapture)
	return recorder, nil
}

// ReplayProjectArtifacts restores only records captured under the exact runID
// and workspace scope. Callers must authorize access to the recorded run.
func ReplayProjectArtifacts(store storage.ExpiringStore, scope, runID string, limits artifact.Limits) (*RecordedProjectArtifacts, error) {
	if store == nil || strings.TrimSpace(scope) == "" || strings.ContainsRune(scope, 0) || len(scope) > 4000 || !workflow.ValidRunID(runID) {
		return nil, errors.New("recorded project artifacts require a store, workspace scope, and complete run ID")
	}
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	return &RecordedProjectArtifacts{store: store, scope: "project-artifact:" + scope, runID: runID, limits: limits}, nil
}

func (records *RecordedProjectArtifacts) RestoreProjectArtifacts(ctx context.Context, source workflow.ProjectArtifact, root string) error {
	_, err := records.RestoreProjectArtifactsWithVariables(ctx, source, root)
	return err
}

func (records *RecordedProjectArtifacts) RestoreProjectArtifactsWithVariables(ctx context.Context, source workflow.ProjectArtifact, root string) (map[string]string, error) {
	if err := source.Validate(); err != nil {
		return nil, err
	}
	data, _ := json.Marshal([5]string{records.scope, records.runID, source.Project, source.Ref, source.JobID})
	sum := sha256.Sum256(data)
	id := hex.EncodeToString(sum[:])
	snapshot, err := records.snapshot(ctx, id, source)
	if err != nil {
		return nil, err
	}
	if snapshot.Files != "" {
		stored, err := artifact.Load(ctx, records.store, records.scope, records.fileIdentity(snapshot.Files))
		if err != nil {
			return nil, fmt.Errorf("open recorded project artifact files: %w", err)
		}
		var size int64
		paths := stored.Paths()
		if len(paths) > records.limits.Files {
			return nil, fmt.Errorf("recorded project artifact file count: %w", artifact.ErrLimit)
		}
		for _, path := range paths {
			fileSize, found := stored.Size(path)
			if !found || fileSize > records.limits.FileBytes || fileSize > records.limits.TotalBytes-size {
				return nil, fmt.Errorf("recorded project artifact file size: %w", artifact.ErrLimit)
			}
			size += fileSize
		}
		if err := artifact.Materialize(ctx, stored, root); err != nil {
			return nil, err
		}
	}
	return maps.Clone(snapshot.Variables), nil
}

func (records *RecordedProjectArtifacts) fileIdentity(id string) artifact.Identity {
	return artifact.Identity{RunID: records.runID, JobID: id, Attempt: 1}
}

func (records *RecordedProjectArtifacts) snapshot(ctx context.Context, id string, source workflow.ProjectArtifact) (projectArtifactSnapshot, error) {
	for {
		if err := ctx.Err(); err != nil {
			return projectArtifactSnapshot{}, err
		}
		snapshot, err := records.readSnapshot(ctx, id)
		if !errors.Is(err, storage.ErrNotFound) {
			return snapshot, err
		}
		if records.provider == nil {
			return projectArtifactSnapshot{}, errors.New("artifact was not recorded for this run or its retention expired")
		}
		records.mu.Lock()
		if pending := records.pending[id]; pending != nil {
			records.mu.Unlock()
			select {
			case <-pending.done:
				if errors.Is(pending.err, context.Canceled) || errors.Is(pending.err, context.DeadlineExceeded) {
					continue
				}
				return pending.artifact, pending.err
			case <-ctx.Done():
				return projectArtifactSnapshot{}, ctx.Err()
			}
		}
		pending := &projectArtifactCapture{done: make(chan struct{})}
		records.pending[id] = pending
		records.mu.Unlock()
		// A previous owner may have published after our first lookup.
		pending.artifact, pending.err = records.readSnapshot(ctx, id)
		if errors.Is(pending.err, storage.ErrNotFound) {
			pending.artifact, pending.err = records.captureSnapshot(ctx, id, source)
		}
		records.mu.Lock()
		delete(records.pending, id)
		close(pending.done)
		records.mu.Unlock()
		return pending.artifact, pending.err
	}
}

func (records *RecordedProjectArtifacts) captureSnapshot(ctx context.Context, id string, source workflow.ProjectArtifact) (projectArtifactSnapshot, error) {
	root, err := os.MkdirTemp("", "nod-project-artifact-")
	if err != nil {
		return projectArtifactSnapshot{}, err
	}
	defer os.RemoveAll(root)
	snapshot := projectArtifactSnapshot{Version: 1}
	if reports, ok := records.provider.(engine.ProjectArtifactVariablesRestorer); ok {
		snapshot.Variables, err = reports.RestoreProjectArtifactsWithVariables(ctx, source, root)
	} else {
		err = records.provider.RestoreProjectArtifacts(ctx, source, root)
	}
	if err != nil {
		return projectArtifactSnapshot{}, err
	}
	paths, err := pathglob.SelectWithLinks(ctx, root, []string{"**/*"}, nil, records.limits.Files)
	if err != nil {
		return projectArtifactSnapshot{}, fmt.Errorf("select project artifact files for recording: %w", err)
	}
	now := records.store.Now()
	if len(paths) > 0 {
		output, err := artifact.NewOutput(paths, artifact.OnSuccess)
		if err != nil {
			return projectArtifactSnapshot{}, err
		}
		snapshot.Files, err = engine.NewRunID()
		if err != nil {
			return projectArtifactSnapshot{}, err
		}
		if _, err := artifact.PublishWorkspace(ctx, records.store, records.scope, root, records.fileIdentity(snapshot.Files), output, records.limits); err != nil {
			return projectArtifactSnapshot{}, err
		}
	}
	data, err := json.Marshal(snapshot)
	if err != nil || len(data) > maxProjectArtifactMetadata {
		return projectArtifactSnapshot{}, errors.New("project artifact report exceeds the recording size limit")
	}
	if err := ctx.Err(); err != nil {
		return projectArtifactSnapshot{}, err
	}
	_, err = storage.Publish(records.store, storage.Record{
		Version: 1, Kind: projectArtifactKind, ID: id, Created: now, Expires: now.Add(projectArtifactRetention),
	}, bytes.NewReader(data))
	if err != nil {
		return projectArtifactSnapshot{}, err
	}
	return snapshot, nil
}

type projectArtifactMetadata struct {
	contents bytes.Buffer
	ctx      context.Context
}

func (buffer *projectArtifactMetadata) Write(data []byte) (int, error) {
	if err := buffer.ctx.Err(); err != nil {
		return 0, err
	}
	if len(data) > maxProjectArtifactMetadata-buffer.contents.Len() {
		return 0, errors.New("recorded project artifact metadata exceeds the size limit")
	}
	return buffer.contents.Write(data)
}

func (records *RecordedProjectArtifacts) readSnapshot(ctx context.Context, id string) (projectArtifactSnapshot, error) {
	record, err := records.store.Lookup(projectArtifactKind, id, records.store.Now())
	if err != nil {
		return projectArtifactSnapshot{}, err
	}
	var data = projectArtifactMetadata{ctx: ctx}
	if err := records.store.Read(record, &data); err != nil {
		return projectArtifactSnapshot{}, err
	}
	var snapshot projectArtifactSnapshot
	if json.Unmarshal(data.contents.Bytes(), &snapshot) != nil || snapshot.Version != 1 || snapshot.Files != "" && !workflow.ValidRunID(snapshot.Files) {
		return projectArtifactSnapshot{}, errors.New("invalid recorded project artifact metadata")
	}
	return snapshot, nil
}
