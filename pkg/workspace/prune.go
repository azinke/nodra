package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/engine"
)

// PruneOptions configures Prune.
type PruneOptions struct {
	// Retention is how long kept workspaces survive; older ones are removed.
	Retention time.Duration
	// Now returns the current time; nil means time.Now.
	Now func() time.Time
	// BeforeRemove runs for each inactive run while its lease is held, before
	// any of its files are removed. Runs marked as using containers are not
	// pruned without this callback. An error skips the run, for example when
	// its containers cannot be confirmed stopped.
	BeforeRemove func(ctx context.Context, run Run) error
}

// Run describes an inactive run about to be pruned.
type Run struct {
	ID string
	// Containers reports that the run was created with Options.Containers.
	Containers bool
	// Runtimes identify the executables and client contexts used by the run.
	Runtimes []engine.ContainerRuntime
}

// PruneResult reports what Prune did.
type PruneResult struct {
	// Runs lists run IDs whose directories were removed.
	Runs []string
	// Kept counts kept workspaces that are still retained.
	Kept int
}

// Prune removes leftovers of runs that are no longer active in any process
// and kept workspaces older than the retention. Runs whose lease is held, or
// cannot be tested, are skipped. A missing root is not an error.
func Prune(ctx context.Context, root string, options PruneOptions) (PruneResult, error) {
	var result PruneResult
	if ctx == nil {
		return result, errors.New("workspace prune requires context")
	}
	now := time.Now
	if options.Now != nil {
		now = options.Now
	}
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if !info.IsDir() {
		return result, fmt.Errorf("workspace root %s must be a directory, not a symlink or file", root)
	}
	if marker, err := os.Lstat(filepath.Join(root, rootMarker)); err != nil || !marker.Mode().IsRegular() {
		return result, fmt.Errorf("%s is not a nod workspace root (missing %s); refusing to prune", root, rootMarker)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return result, err
	}
	var errs []error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return result, errors.Join(append(errs, err)...)
		}
		if !entry.IsDir() || !validRunID(entry.Name()) {
			continue
		}
		removed, kept, err := pruneRun(ctx, filepath.Join(root, entry.Name()), now(), options)
		if err != nil {
			errs = append(errs, fmt.Errorf("prune run %s: %w", entry.Name(), err))
		}
		result.Kept += kept
		if removed {
			result.Runs = append(result.Runs, entry.Name())
		}
	}
	return result, errors.Join(errs...)
}

func pruneRun(ctx context.Context, dir string, now time.Time, options PruneOptions) (removed bool, kept int, err error) {
	lease, held, err := lockLease(dir, false)
	if err != nil || !held || lease == nil {
		return false, 0, err
	}
	mark, readErr := io.ReadAll(io.NewSectionReader(lease, 0, maxLeaseBytes+1))
	if readErr != nil {
		return false, 0, errors.Join(fmt.Errorf("read lease marker: %w", readErr), lease.Close())
	}
	content := string(mark)
	if len(mark) > maxLeaseBytes || content != "" && !strings.HasPrefix(content, containersMark) {
		return false, 0, errors.Join(errors.New("invalid workspace lease marker"), lease.Close())
	}
	run := Run{ID: filepath.Base(dir), Containers: content != ""}
	if content != "" {
		rest := strings.TrimPrefix(content, containersMark)
		if rest != "" && !strings.HasSuffix(rest, "\n") {
			return false, 0, errors.Join(errors.New("invalid container runtime record"), lease.Close())
		}
		seen := make(map[string]bool)
		for _, line := range strings.Split(strings.TrimSuffix(rest, "\n"), "\n") {
			if line == "" && rest == "" {
				break
			}
			var runtime engine.ContainerRuntime
			if strings.HasPrefix(line, "{") {
				if err := json.Unmarshal([]byte(line), &runtime); err != nil {
					return false, 0, errors.Join(fmt.Errorf("invalid container runtime record: %w", err), lease.Close())
				}
			} else {
				runtime.Path = line
			}
			if !filepath.IsAbs(runtime.Path) || strings.ContainsAny(runtime.Path, "\x00\r\n") {
				return false, 0, errors.Join(errors.New("invalid container runtime path"), lease.Close())
			}
			if !seen[line] {
				seen[line] = true
				run.Runtimes = append(run.Runtimes, runtime)
			}
		}
	}
	if run.Containers && options.BeforeRemove == nil {
		return false, 0, errors.Join(errors.New("run may have containers but no cleanup callback was provided"), lease.Close())
	}
	if options.BeforeRemove != nil {
		if err := options.BeforeRemove(ctx, run); err != nil {
			return false, 0, errors.Join(err, lease.Close())
		}
	}
	retention := options.Retention
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, 0, errors.Join(err, lease.Close())
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(dir, name)
		switch {
		case name == leaseName:
		case entry.IsDir():
			marker, err := os.Lstat(path + keptSuffix)
			if err == nil && marker.Mode().IsRegular() && now.Sub(marker.ModTime()) <= retention {
				kept++
				continue
			}
			errs = append(errs, removeAll(path))
		case strings.HasSuffix(name, keptSuffix) && entry.Type().IsRegular():
			if _, err := os.Lstat(strings.TrimSuffix(path, keptSuffix)); errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, os.Remove(path))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return false, kept, errors.Join(err, lease.Close())
	}
	if err := removeIfIdle(dir, lease); err != nil {
		return false, kept, err
	}
	_, err = os.Lstat(dir)
	return errors.Is(err, fs.ErrNotExist), kept, nil
}
