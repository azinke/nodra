// Package transfer keeps job artifacts, caches and Pages deployments in a content store. It
// implements the engine's FileStore port with the artifact and cache formats.
package transfer

import (
	"context"
	"errors"
	"fmt"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/cache"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/pages"
	"github.com/azinke/nodra/pkg/pathglob"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/workflow"
)

// Files stores artifacts and caches under one scope of an expiring store.
type Files struct {
	store  storage.ExpiringStore
	caches *storage.Cache
	scope  string
}

var (
	_ engine.FileStore      = (*Files)(nil)
	_ engine.PagesPublisher = (*Files)(nil)
)

// New returns a FileStore partitioning its records by scope.
func New(store storage.ExpiringStore, scope string) (*Files, error) {
	if store == nil || scope == "" {
		return nil, errors.New("file transfer requires a store and a scope")
	}
	caches, err := storage.NewCache(store)
	if err != nil {
		return nil, fmt.Errorf("open cache: %w", err)
	}
	return &Files{store: store, caches: caches, scope: scope}, nil
}

func (files *Files) RestoreArtifacts(ctx context.Context, producer engine.JobIdentity, root string) error {
	stored, err := artifact.Load(ctx, files.store, files.scope, identity(producer))
	if err != nil {
		return fmt.Errorf("load: %w", err)
	}
	if err := artifact.Materialize(ctx, stored, root); err != nil {
		return fmt.Errorf("extract: %w", err)
	}
	return nil
}

func (files *Files) PublishArtifacts(ctx context.Context, job engine.JobIdentity, spec workflow.ArtifactSpec, root string) (bool, error) {
	selected, err := pathglob.Select(ctx, root, spec.Paths, spec.Exclude, artifact.MaxFiles)
	if err != nil {
		return false, fmt.Errorf("select: %w", err)
	}
	if len(selected) == 0 {
		return false, nil
	}
	output, err := artifact.NewOutput(selected, spec.When)
	if err != nil {
		return false, fmt.Errorf("select: %w", err)
	}
	if _, err := artifact.PublishWorkspace(ctx, files.store, files.scope, root, identity(job), output); err != nil {
		return false, err
	}
	return true, nil
}

// PublishPages deploys the publish directory of the job's stored artifacts.
func (files *Files) PublishPages(ctx context.Context, job engine.JobIdentity, spec workflow.Pages) error {
	stored, err := artifact.Load(ctx, files.store, files.scope, identity(job))
	if err != nil {
		return fmt.Errorf("load artifacts: %w", err)
	}
	_, err = pages.Publish(ctx, files.store, files.scope, stored, spec)
	return err
}

func (files *Files) RestoreCache(ctx context.Context, key, root string) (bool, error) {
	return cache.Restore(ctx, files.caches, files.scope, key, root)
}

func (files *Files) SaveCache(ctx context.Context, spec workflow.CacheSpec, root string) error {
	selected, err := pathglob.Select(ctx, root, spec.Paths, nil, cache.MaxFiles)
	if err != nil {
		return fmt.Errorf("select: %w", err)
	}
	return cache.Save(ctx, files.caches, files.scope, spec.Key, root, selected, cache.DefaultRetention)
}

func identity(job engine.JobIdentity) artifact.Identity {
	return artifact.Identity{RunID: job.RunID, JobID: job.JobID, Attempt: job.Attempt}
}
