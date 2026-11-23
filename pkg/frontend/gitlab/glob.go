package gitlab

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/pathglob"
)

const maxRepositoryEntries = 100_000

type repositoryPath struct {
	name      string
	directory bool
}

type repositoryIndex struct {
	paths   []repositoryPath
	matches map[string]bool
}

func (loader *sourceLoader) repositoryIndex() (*repositoryIndex, error) {
	if loader.index != nil {
		return loader.index, nil
	}
	index := &repositoryIndex{paths: make([]repositoryPath, 0, 256), matches: make(map[string]bool)}
	err := filepath.WalkDir(loader.root, func(pathname string, entry fs.DirEntry, walkErr error) error {
		if err := loader.ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return fmt.Errorf("scan repository path %q: %w", pathname, walkErr)
		}
		if pathname == loader.root {
			return nil
		}
		relative, err := filepath.Rel(loader.root, pathname)
		if err != nil {
			return fmt.Errorf("resolve repository path %q: %w", pathname, err)
		}
		name := filepath.ToSlash(relative)
		if entry.IsDir() && (name == ".git" || strings.HasPrefix(name, ".git/")) {
			return filepath.SkipDir
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		index.paths = append(index.paths, repositoryPath{name: name, directory: entry.IsDir()})
		if len(index.paths) > maxRepositoryEntries {
			return errors.New("repository scan exceeds 100000 paths")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(index.paths, func(i, j int) bool { return index.paths[i].name < index.paths[j].name })
	loader.globChecks.ScaleForEntries(len(index.paths))
	loader.index = index
	return index, nil
}

func (index *repositoryIndex) exists(pattern string, checks *pathglob.Budget) (bool, error) {
	if matched, exists := index.matches[pattern]; exists {
		return matched, nil
	}
	glob, err := pathglob.Compile(pattern)
	if err != nil {
		return false, err
	}
	directory := strings.HasSuffix(pattern, "/")
	for _, entry := range index.paths {
		if directory != entry.directory {
			continue
		}
		matched, err := glob.Match(entry.name, checks)
		if err != nil {
			return false, err
		}
		if matched {
			index.matches[pattern] = true
			return true, nil
		}
	}
	index.matches[pattern] = false
	return false, nil
}
