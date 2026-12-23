package pathglob

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
)

// MaxSelectEntries bounds the number of workspace entries Select inspects.
const MaxSelectEntries = 100_000

// ErrTooManyFiles reports a selection exceeding the caller's file limit.
var ErrTooManyFiles = errors.New("path selection exceeds the file limit")

// Select returns the sorted, slash-separated relative names of regular files
// under root that match an include pattern and no exclude pattern. A matching
// directory selects every regular file beneath it, while exclude patterns are
// not recursive and only match files, as in GitLab. Directories that cannot
// contain a selected file are not visited. Symbolic links and special
// files are never followed or selected; callers must still open selected files
// without following links because the tree may change after selection.
func Select(ctx context.Context, root string, include, exclude []string, limit int) ([]string, error) {
	return selectEntries(ctx, root, include, exclude, limit, false)
}

// SelectWithLinks is like Select but also selects symbolic links, including
// links to directories, as entries of their own. Links are never followed.
func SelectWithLinks(ctx context.Context, root string, include, exclude []string, limit int) ([]string, error) {
	return selectEntries(ctx, root, include, exclude, limit, true)
}

func selectEntries(ctx context.Context, root string, include, exclude []string, limit int, links bool) ([]string, error) {
	includes, err := compileAll(include)
	if err != nil {
		return nil, err
	}
	excludes, err := compileAll(exclude)
	if err != nil {
		return nil, err
	}
	budget := &Budget{}
	budget.ScaleForEntries(MaxSelectEntries)
	matches := func(patterns []Pattern, name string, prefix bool) (bool, error) {
		for _, pattern := range patterns {
			matched, err := pattern.match(name, prefix, budget)
			if err != nil || matched {
				return matched, err
			}
		}
		return false, nil
	}

	var selected []string
	var selectedDirs []string
	entries := 0
	err = filepath.WalkDir(root, func(pathname string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if pathname == root {
			return nil
		}
		if entries++; entries > MaxSelectEntries {
			return fmt.Errorf("path selection exceeds %d entries", MaxSelectEntries)
		}
		relative, err := filepath.Rel(root, pathname)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(relative)
		inherited := underAny(selectedDirs, name)
		if entry.IsDir() {
			if inherited {
				return nil
			}
			included, err := matches(includes, name, false)
			if err != nil {
				return err
			}
			if included {
				selectedDirs = append(selectedDirs, name+"/")
				return nil
			}
			reachable, err := matches(includes, name, true)
			if err != nil {
				return err
			}
			if !reachable {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() && !(links && entry.Type() == fs.ModeSymlink) {
			return nil
		}
		included := inherited
		if !included {
			if included, err = matches(includes, name, false); err != nil {
				return err
			}
		}
		if !included {
			return nil
		}
		excluded, err := matches(excludes, name, false)
		if err != nil || excluded {
			return err
		}
		if len(selected) >= limit {
			return ErrTooManyFiles
		}
		selected = append(selected, name)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(selected)
	return selected, nil
}

func compileAll(patterns []string) ([]Pattern, error) {
	compiled := make([]Pattern, len(patterns))
	for index, pattern := range patterns {
		var err error
		if compiled[index], err = Compile(pattern); err != nil {
			return nil, fmt.Errorf("invalid path pattern %q: %w", pattern, err)
		}
	}
	return compiled, nil
}

func underAny(directories []string, name string) bool {
	for _, directory := range directories {
		if strings.HasPrefix(name, directory) {
			return true
		}
	}
	return false
}
