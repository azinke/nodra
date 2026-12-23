// Package transfer keeps job artifacts, caches and Pages deployments in a content store. It
// implements the engine's FileStore port with the artifact and cache formats.
package transfer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/cache"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/fsroot"
	"github.com/azinke/nodra/pkg/pages"
	"github.com/azinke/nodra/pkg/pathglob"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/workflow"
)

// Files stores artifacts and caches under one scope of an expiring store.
type Files struct {
	store            storage.ExpiringStore
	caches           *storage.Cache
	scope            string
	limits           artifact.Limits
	pagesMaxSiteSize int64
}

var (
	_ engine.FileStore      = (*Files)(nil)
	_ engine.PagesPublisher = (*Files)(nil)
)

// New returns a FileStore partitioning its records by scope and publishing
// artifacts within limits.
func New(store storage.ExpiringStore, scope string, limits artifact.Limits) (*Files, error) {
	return NewWithLimits(store, scope, limits, pages.MaxSiteBytes, storage.MaxCacheBytes)
}

// NewWithLimits returns a FileStore with configurable Pages site and cache
// archive limits.
func NewWithLimits(store storage.ExpiringStore, scope string, limits artifact.Limits, pagesMaxSiteSize, cacheMaxSize int64) (*Files, error) {
	if store == nil || scope == "" {
		return nil, errors.New("file transfer requires a store and a scope")
	}
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	if pagesMaxSiteSize < 1 || pagesMaxSiteSize > pages.MaxSiteBytesCeiling {
		return nil, fmt.Errorf("Pages site size limit must be between 1 and %d bytes", pages.MaxSiteBytesCeiling)
	}
	caches, err := storage.NewCacheWithLimit(store, cacheMaxSize)
	if err != nil {
		return nil, fmt.Errorf("open cache: %w", err)
	}
	return &Files{store: store, caches: caches, scope: scope, limits: limits, pagesMaxSiteSize: pagesMaxSiteSize}, nil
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
	selected, err := pathglob.SelectWithLinks(ctx, root, spec.Paths, spec.Exclude, files.limits.Files)
	if errors.Is(err, pathglob.ErrTooManyFiles) {
		err := &artifact.LimitError{Kind: artifact.LimitFiles, Limit: int64(files.limits.Files),
			Detail: fmt.Sprintf("more than %d files match", files.limits.Files)}
		return false, fmt.Errorf("select: %w%s", err, limitHint(err))
	}
	if err != nil {
		return false, fmt.Errorf("select: %w", err)
	}
	if spec.Untracked {
		untracked, err := untrackedFiles(ctx, root)
		if err != nil {
			return false, fmt.Errorf("select untracked files: %w", err)
		}
		selected, err = mergeArtifactFiles(ctx, selected, untracked, spec.Exclude, files.limits.Files)
		if err != nil {
			return false, err
		}
	}
	selected, skipped, err := dropUnsafeLinks(root, selected)
	if err != nil {
		return false, fmt.Errorf("select: %w", err)
	}
	downloadable := make(map[string]bool, len(selected))
	for _, name := range selected {
		downloadable[name] = true
	}
	metadata := artifact.Metadata{Name: spec.Name, ExposeAs: spec.ExposeAs, Access: spec.Access, Public: spec.Public}
	reportSpecs := append([]artifact.Report(nil), spec.Reports...)
	if len(spec.DotenvReports) > 0 {
		reportSpecs = append(reportSpecs, artifact.Report{Type: "dotenv", Paths: spec.DotenvReports})
	}
	for _, report := range reportSpecs {
		reports, err := pathglob.Select(ctx, root, report.Paths, nil, files.limits.Files)
		if errors.Is(err, pathglob.ErrTooManyFiles) {
			err := &artifact.LimitError{Kind: artifact.LimitFiles, Limit: int64(files.limits.Files),
				Detail: fmt.Sprintf("more than %d %s reports match", files.limits.Files, report.Type)}
			return false, fmt.Errorf("select: %w%s", err, limitHint(err))
		}
		if err != nil {
			return false, fmt.Errorf("select %s reports: %w", report.Type, err)
		}
		if len(reports) > 0 {
			metadata.Reports = append(metadata.Reports, artifact.Report{Type: report.Type, Paths: reports, Format: report.Format})
		}
		if report.Type == "dotenv" {
			for _, name := range reports {
				downloadable[name] = true
			}
		}
		seen := make(map[string]bool, len(selected)+len(reports))
		for _, name := range selected {
			seen[name] = true
		}
		for _, name := range reports {
			if !seen[name] {
				selected = append(selected, name)
				seen[name] = true
			}
		}
		if len(selected) > files.limits.Files {
			err := &artifact.LimitError{Kind: artifact.LimitFiles, Limit: int64(files.limits.Files),
				Detail: fmt.Sprintf("more than %d files match", files.limits.Files)}
			return false, fmt.Errorf("select: %w%s", err, limitHint(err))
		}
		sort.Strings(selected)
	}
	if len(selected) == 0 {
		return false, skippedLinks(skipped)
	}
	output, err := artifact.NewOutput(selected, spec.When)
	if err != nil {
		return false, fmt.Errorf("select: %w", err)
	}
	output, err = output.WithMetadata(metadata, spec.ExpireIn)
	if err != nil {
		return false, fmt.Errorf("metadata: %w", err)
	}
	var reportOnly []string
	for _, name := range selected {
		if !downloadable[name] {
			reportOnly = append(reportOnly, name)
		}
	}
	output, err = output.WithReportOnly(reportOnly)
	if err != nil {
		return false, fmt.Errorf("report selection: %w", err)
	}
	if _, err := artifact.PublishWorkspace(ctx, files.store, files.scope, root, identity(job), output, files.limits); err != nil {
		return false, fmt.Errorf("%w%s", err, limitHint(err))
	}
	return true, skippedLinks(skipped)
}

// PublishPages deploys the publish directory of the job's stored artifacts.
func (files *Files) PublishPages(ctx context.Context, job engine.JobIdentity, spec workflow.Pages) error {
	stored, err := artifact.Load(ctx, files.store, files.scope, identity(job))
	if err != nil {
		return fmt.Errorf("load artifacts: %w", err)
	}
	_, err = pages.PublishWithLimit(ctx, files.store, files.scope, stored, spec, files.pagesMaxSiteSize)
	return err
}

func (files *Files) RestoreCache(ctx context.Context, key, root string) (bool, error) {
	found, err := cache.Restore(ctx, files.caches, files.scope, key, root)
	if err != nil {
		return found, fmt.Errorf("%w%s", err, CacheLimitHint(err, files.caches.MaxBytes()))
	}
	return found, nil
}

func (files *Files) SaveCache(ctx context.Context, spec workflow.CacheSpec, root string) error {
	selected, err := pathglob.SelectWithLinks(ctx, root, spec.Paths, nil, cache.MaxFiles)
	if err != nil {
		return fmt.Errorf("select: %w", err)
	}
	if spec.Untracked {
		untracked, err := untrackedFiles(ctx, root)
		if err != nil {
			return fmt.Errorf("select untracked files: %w", err)
		}
		selected = mergeExactFiles(selected, untracked)
		if len(selected) > cache.MaxFiles {
			return fmt.Errorf("more than %d cache files match", cache.MaxFiles)
		}
	}
	selected, skipped, err := dropUnsafeLinks(root, selected)
	if err != nil {
		return fmt.Errorf("select: %w", err)
	}
	if err := cache.Save(ctx, files.caches, files.scope, spec.Key, root, selected, cache.DefaultRetention); err != nil {
		return fmt.Errorf("%w%s", err, CacheLimitHint(err, files.caches.MaxBytes()))
	}
	return skippedLinks(skipped)
}

// dropUnsafeLinks separates the selected symbolic links that cannot be stored
// from the names to store.
func dropUnsafeLinks(root string, selected []string) (stored, skipped []string, err error) {
	stored = make([]string, 0, len(selected))
	for _, name := range selected {
		file := filepath.Join(root, filepath.FromSlash(name))
		if info, err := os.Lstat(file); err == nil && info.Mode().Type() == fs.ModeSymlink {
			target, err := os.Readlink(file)
			if err != nil {
				return nil, nil, err
			}
			if !fsroot.ValidLink(name, filepath.ToSlash(target)) {
				skipped = append(skipped, name)
				continue
			}
		}
		stored = append(stored, name)
	}
	return stored, skipped, nil
}

// skippedLinks reports the links dropUnsafeLinks left out of a completed
// transfer as one warning.
func skippedLinks(skipped []string) error {
	if len(skipped) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %q is a symbolic link that is absolute or may leave the workspace (links skipped: %d)",
		engine.ErrEntriesSkipped, skipped[0], len(skipped))
}

func untrackedFiles(ctx context.Context, root string) ([]string, error) {
	repository := exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--is-inside-work-tree")
	if output, err := repository.Output(); err != nil || !strings.Contains(string(output), "true") {
		return walkFiles(ctx, root)
	}
	command := exec.CommandContext(ctx, "git", "-C", root, "ls-files", "--others", "--exclude-standard", "-z", "--")
	output, err := command.Output()
	if err == nil {
		values := make([]string, 0)
		for _, name := range strings.Split(string(output), "\x00") {
			if name != "" {
				info, statErr := os.Lstat(filepath.Join(root, filepath.FromSlash(name)))
				if statErr == nil && storable(info.Mode()) {
					values = append(values, filepath.ToSlash(name))
				}
			}
		}
		sort.Strings(values)
		return values, nil
	}
	return nil, fmt.Errorf("git ls-files --others: %w", err)
}

// storable reports whether mode is that of a regular file or symbolic link.
func storable(mode fs.FileMode) bool {
	return mode.IsRegular() || mode.Type() == fs.ModeSymlink
}

func walkFiles(ctx context.Context, root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(file string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if file == root {
				return nil
			}
			name, err := filepath.Rel(root, file)
			if err != nil {
				return err
			}
			if name == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if storable(entry.Type()) {
			name, err := filepath.Rel(root, file)
			if err != nil {
				return err
			}
			if name == ".git" {
				return nil
			}
			files = append(files, filepath.ToSlash(name))
		}
		return nil
	})
	sort.Strings(files)
	return files, err
}

func mergeExactFiles(selected, extra []string) []string {
	seen := make(map[string]bool, len(selected)+len(extra))
	result := make([]string, 0, len(selected)+len(extra))
	for _, name := range append(append([]string(nil), selected...), extra...) {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		result = append(result, name)
	}
	sort.Strings(result)
	return result
}

func mergeArtifactFiles(ctx context.Context, selected, untracked, excludes []string, limit int) ([]string, error) {
	compiled := make([]pathglob.Pattern, 0, len(excludes))
	for _, exclude := range excludes {
		pattern, err := pathglob.Compile(exclude)
		if err != nil {
			return nil, fmt.Errorf("exclude untracked files: %w", err)
		}
		compiled = append(compiled, pattern)
	}
	filtered := append([]string(nil), selected...)
	var budget pathglob.Budget
	budget.ScaleForEntries(len(untracked))
	for _, name := range untracked {
		excluded := false
		for _, pattern := range compiled {
			matched, err := pattern.Match(name, &budget)
			if err != nil {
				return nil, fmt.Errorf("exclude untracked file %q: %w", name, err)
			}
			if matched {
				excluded = true
				break
			}
		}
		if !excluded {
			filtered = append(filtered, name)
		}
	}
	filtered = mergeExactFiles(filtered, nil)
	if len(filtered) > limit {
		return nil, &artifact.LimitError{Kind: artifact.LimitFiles, Limit: int64(limit),
			Detail: fmt.Sprintf("more than %d files match", limit)}
	}
	return filtered, nil
}

// limitHint names the setting that raises an exceeded artifact limit, or
// reports that the limit is a hard ceiling.
func limitHint(err error) string {
	var limit *artifact.LimitError
	if !errors.As(err, &limit) {
		return ""
	}
	setting, ceiling := "artifact_max_files", int64(artifact.MaxFiles)
	switch limit.Kind {
	case artifact.LimitFileBytes:
		setting, ceiling = "artifact_max_file_size", artifact.MaxFileBytes
	case artifact.LimitTotalBytes:
		setting, ceiling = "artifact_max_total_size", artifact.MaxTotalBytes
	}
	return settingHint(setting, limit.Limit, ceiling, "artifacts")
}

// CacheLimitHint is like limitHint for a cache archive exceeding limit.
func CacheLimitHint(err error, limit int64) string {
	if !errors.Is(err, storage.ErrCacheTooLarge) {
		return ""
	}
	return settingHint("cache_max_size", limit, storage.MaxCacheBytesCeiling, "cache")
}

func settingHint(setting string, limit, ceiling int64, content string) string {
	if limit >= ceiling {
		return fmt.Sprintf(" (%s is at its hard ceiling; reduce the %s)", setting, content)
	}
	return fmt.Sprintf(" (raise %s with nod config set, .nod.yaml or NOD_%s)", setting, strings.ToUpper(setting))
}

func identity(job engine.JobIdentity) artifact.Identity {
	return artifact.Identity{RunID: job.RunID, JobID: job.JobID, Attempt: job.Attempt}
}
