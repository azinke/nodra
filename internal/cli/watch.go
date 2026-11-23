package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type watchedFile struct {
	mode     fs.FileMode
	size     int64
	mod      time.Time
	digest   [sha256.Size]byte
	identity fs.FileInfo
}

// canonicalWatchPath resolves existing parents as well as complete paths, so
// storage roots excluded before their creation use the same alias as files.
func canonicalWatchPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			for index := len(missing) - 1; index >= 0; index-- {
				resolved = filepath.Join(resolved, missing[index])
			}
			return resolved, nil
		}
		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(path) == path {
			return "", err
		}
		missing = append(missing, filepath.Base(path))
		path = filepath.Dir(path)
	}
}

func (app *application) watchExclusions(s settings.Settings) ([]string, error) {
	pool, err := app.runnerStateRoot()
	if err != nil {
		return nil, err
	}
	return []string{s.StorageRoot, scratchRoot(s), pool}, nil
}

func watchSnapshot(ctx context.Context, root string, git bool, excluded []string, content ...bool) (map[string]watchedFile, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	canonicalExcluded := make([]string, 0, len(excluded))
	for _, path := range excluded {
		if path == "" {
			continue
		}
		resolved, err := canonicalWatchPath(path)
		if err != nil {
			return nil, err
		}
		canonicalExcluded = append(canonicalExcluded, resolved)
	}
	excluded = canonicalExcluded
	hashContent := len(content) != 0 && content[0]
	files := make(map[string]watchedFile)
	add := func(path string, info fs.FileInfo) error {
		if info.Mode().IsRegular() || info.Mode()&fs.ModeSymlink != 0 {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			entry := watchedFile{mode: info.Mode(), size: info.Size(), mod: info.ModTime(), identity: info}
			if hashContent && info.Mode()&fs.ModeSymlink != 0 {
				target, err := os.Readlink(path)
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				if err != nil {
					return err
				}
				entry.digest = sha256.Sum256([]byte(target))
			} else if hashContent {
				file, err := os.Open(path)
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				if err != nil {
					return err
				}
				digest := sha256.New()
				_, readErr := io.Copy(digest, contextReader{ctx: ctx, reader: file})
				if err := errors.Join(readErr, file.Close()); err != nil {
					return err
				}
				copy(entry.digest[:], digest.Sum(nil))
			}
			files[filepath.ToSlash(rel)] = entry
		}
		return nil
	}
	if git {
		list, err := localContextGit(ctx, root, "-c", "core.fsmonitor=false", "ls-files", "--cached", "--others", "--exclude-standard", "-z")
		if err != nil {
			return nil, err
		}
		for name := range strings.SplitSeq(list, "\x00") {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if name == "" || strings.HasSuffix(name, "/") {
				continue
			}
			path := filepath.Join(root, filepath.FromSlash(name))
			if pathIsWithinAny(path, excluded) {
				continue
			}
			info, err := os.Lstat(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if err := add(path, info); err != nil {
				return nil, err
			}
		}
		return files, nil
	}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path != root {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path != root && (entry.Name() == ".git" || pathIsWithinAny(path, excluded)) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		return add(path, info)
	})
	return files, err
}

func changedWatchPaths(before, after map[string]watchedFile) []string {
	var changed []string
	for path, old := range before {
		if current, exists := after[path]; !exists || current.mode != old.mode || current.size != old.size || current.mod != old.mod || current.digest != old.digest || !os.SameFile(current.identity, old.identity) {
			changed = append(changed, path)
		}
	}
	for path := range after {
		if _, exists := before[path]; !exists {
			changed = append(changed, path)
		}
	}
	slices.Sort(changed)
	return changed
}

func watchRunArgs(cmd *cobra.Command, jobs []string) []string {
	args := []string{"run", "--watch=false"}
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		if flag.Name == "watch" || flag.Name == "watch-interval" || flag.Name == "watch-content" {
			return
		}
		if flag.Value.Type() == "stringArray" {
			values, _ := cmd.Flags().GetStringArray(flag.Name)
			for _, value := range values {
				args = append(args, "--"+flag.Name+"="+value)
			}
		} else {
			args = append(args, "--"+flag.Name+"="+flag.Value.String())
		}
	})
	return append(append(args, "--"), jobs...)
}

func (app *application) validateWatchOptions(cmd *cobra.Command) error {
	if app.explicitFlag(cmd, "watch-interval") {
		return errors.New("--watch-interval requires --watch")
	}
	if app.explicitFlag(cmd, "watch-content") && workflowFlagRequested(cmd.Flags().Lookup("watch-content")) {
		return errors.New("--watch-content requires --watch")
	}
	return nil
}

func validateWatchInterval(interval time.Duration) error {
	if interval < 100*time.Millisecond {
		return errors.New("--watch-interval must be at least 100ms")
	}
	return nil
}

func (app *application) watchRun(cmd *cobra.Command, jobs []string) error {
	effective, err := app.configure(cmd)
	if err != nil {
		return err
	}
	s := effective.Settings
	watchRoot, err := filepath.EvalSymlinks(s.Workspace)
	if err != nil {
		return app.failure(err, true)
	}
	if s.Format != "text" || s.Isolation != "isolated" {
		return app.failure(errors.New("--watch requires text output and isolated workspaces"), true)
	}
	for _, flag := range []string{"staged", "retry", "shell-on-failure"} {
		if enabled, _ := cmd.Flags().GetBool(flag); enabled {
			return app.failure(fmt.Errorf("--watch cannot be used with --%s", flag), true)
		}
	}
	for _, flag := range []string{"commit", "changed-path", "retry-from", "reuse-from"} {
		if cmd.Flags().Changed(flag) {
			return app.failure(fmt.Errorf("--watch cannot be used with --%s", flag), true)
		}
	}
	if app.explicitFlag(cmd, "failure-shell-wait") {
		return app.failure(errors.New("--watch cannot be used with --failure-shell-wait"), true)
	}
	interval, _ := cmd.Flags().GetDuration("watch-interval")
	content, _ := cmd.Flags().GetBool("watch-content")
	if err := validateWatchInterval(interval); err != nil {
		return app.failure(err, true)
	}
	ctx := cmd.Context()
	inside, _ := localContextGit(ctx, s.Workspace, "rev-parse", "--is-inside-work-tree")
	git := strings.TrimSpace(inside) == "true"
	args := watchRunArgs(cmd, jobs)
	excluded, err := app.watchExclusions(s)
	if err != nil {
		return app.failure(err, true)
	}
	workflowPath, err := canonicalWatchPath(s.File)
	if err != nil {
		return app.failure(err, true)
	}
	if !pathIsWithinAny(workflowPath, []string{watchRoot}) {
		return app.failure(errors.New("--watch requires the workflow file inside the workspace"), true)
	}
	before, err := watchSnapshot(ctx, s.Workspace, git, excluded, content)
	if err != nil {
		return app.failure(err, false)
	}
	options := app.options
	options.watchChanges = nil
	// The replay arguments include saved preferences. Keep their original source.
	options.replayedSavedFlags = app.savedFlags
	for {
		current, err := settings.Load(app.settingsOptions(cmd))
		if err != nil {
			return app.failure(err, settings.IsInvalid(err))
		}
		currentRoot, err := filepath.EvalSymlinks(current.Settings.Workspace)
		if err != nil {
			return app.failure(err, true)
		}
		if currentRoot != watchRoot || current.Settings.Isolation != "isolated" || current.Settings.Format != "text" {
			return app.failure(errors.New("watch workspace, isolation or format changed; restart watch with the new settings"), true)
		}
		excluded, err = app.watchExclusions(current.Settings)
		if err != nil {
			return app.failure(err, true)
		}
		workflowPath, err = canonicalWatchPath(current.Settings.File)
		if err != nil {
			return app.failure(err, true)
		}
		if !pathIsWithinAny(workflowPath, []string{watchRoot}) {
			return app.failure(errors.New("--watch requires the workflow file inside the workspace"), true)
		}
		if Execute(ctx, args, options) == 130 || ctx.Err() != nil {
			app.outcome.ExitCode = 130
			return nil
		}
		_, _ = fmt.Fprintln(app.options.Stderr, "Watching for workspace changes (Ctrl-C to stop)")
		ticker := time.NewTicker(interval)
		var changed []string
		for len(changed) == 0 {
			select {
			case <-ctx.Done():
				ticker.Stop()
				app.outcome.ExitCode = 130
				return nil
			case <-ticker.C:
				after, err := watchSnapshot(ctx, s.Workspace, git, excluded, content)
				if err != nil {
					ticker.Stop()
					return app.failure(err, false)
				}
				changed = changedWatchPaths(before, after)
				before = after
			}
		}
		ticker.Stop()
		options.watchChanges = changed
	}
}
