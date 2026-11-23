package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/fsroot"
)

const (
	maxTreeEntries    = 10_000
	maxTreePathBytes  = 4 << 20
	maxRuleTreeScopes = 16
)

// RepositoryTreeResolver is an optional source transport for rules:exists.
// The returned repository identifies the immutable commit examined.
type RepositoryTreeResolver interface {
	ResolveRepositoryTree(context.Context, RepositoryContext) (RepositoryTree, error)
}

// OfflineRepositoryTreeResolver restricts tree resolution to cached data.
type OfflineRepositoryTreeResolver interface {
	ResolveCachedRepositoryTree(context.Context, RepositoryContext) (RepositoryTree, error)
}

type RepositoryTree struct {
	Repository RepositoryContext     `json:"repository"`
	Entries    []RepositoryTreeEntry `json:"entries"`
}

type RepositoryTreeEntry struct {
	Path      string `json:"path"`
	Directory bool   `json:"directory,omitempty"`
}

func (tree *RepositoryTree) check(project string) error {
	if tree.Repository.Project != project || !commitSHA.MatchString(tree.Repository.Ref) {
		return errors.New("invalid immutable GitLab repository tree identity")
	}
	if len(tree.Entries) > maxTreeEntries {
		return fmt.Errorf("GitLab repository tree exceeds %d entries", maxTreeEntries)
	}
	sort.Slice(tree.Entries, func(i, j int) bool { return tree.Entries[i].Path < tree.Entries[j].Path })
	totalBytes := 0
	for i, entry := range tree.Entries {
		totalBytes += len(entry.Path)
		if totalBytes > maxTreePathBytes {
			return errors.New("GitLab repository tree exceeds path size budget")
		}
		if !validTreePath(entry.Path) || (i > 0 && tree.Entries[i-1].Path == entry.Path) {
			return errors.New("GitLab repository tree contains an invalid or duplicate entry")
		}
	}
	return nil
}

func validTreePath(name string) bool {
	return len(name) <= 4096 && fsroot.ValidName(name)
}

type ruleTreeIndex func(project, ref string) (*repositoryIndex, error)

func (loader *sourceLoader) includeRuleIndex(project, ref string) (*repositoryIndex, error) {
	if project != "" {
		source := RepositoryContext{Project: project, Ref: ref}
		if loader.repository != nil {
			source.Host = loader.repository.Host
		}
		return loader.remoteRuleIndex(source)
	}
	if loader.repository != nil {
		return loader.remoteRuleIndex(*loader.repository)
	}
	if loader.remote {
		return nil, errors.New("include rules:exists requires a repository context for a remote URL")
	}
	return loader.repositoryIndex()
}

func (loader *sourceLoader) remoteRuleIndex(source RepositoryContext) (*repositoryIndex, error) {
	if source.Ref == "" {
		source.Ref = "HEAD"
	}
	if index := loader.ruleTrees[source]; index != nil {
		return index, nil
	}
	if loader.ruleTreeLookups >= maxRuleTreeScopes {
		return nil, fmt.Errorf("rules:exists exceeds %d repository tree lookups", maxRuleTreeScopes)
	}
	loader.ruleTreeLookups++
	var tree RepositoryTree
	var err error
	if loader.offline {
		resolver, ok := loader.resolver.(OfflineRepositoryTreeResolver)
		if !ok {
			return nil, errors.New("rules:exists requires a configured cache-only GitLab repository tree resolver")
		}
		tree, err = resolver.ResolveCachedRepositoryTree(loader.ctx, source)
	} else {
		resolver, ok := loader.resolver.(RepositoryTreeResolver)
		if !ok {
			return nil, errors.New("rules:exists requires a configured GitLab repository tree resolver")
		}
		tree, err = resolver.ResolveRepositoryTree(loader.ctx, source)
	}
	if err != nil {
		return nil, fmt.Errorf("resolve rules:exists repository tree: %w", err)
	}
	if source.Host != "" && !strings.EqualFold(source.Host, tree.Repository.Host) {
		return nil, errors.New("rules:exists repository host does not match the requested host")
	}
	if tree.Repository.Host == "" || strings.ContainsAny(tree.Repository.Host, "/@?#\\\r\n\x00") {
		return nil, errors.New("rules:exists repository tree has an invalid host")
	}
	// A resolver may return a cached slice owned by its caller.
	tree.Entries = append([]RepositoryTreeEntry(nil), tree.Entries...)
	if err := tree.check(source.Project); err != nil {
		return nil, err
	}
	if commitSHA.MatchString(source.Ref) && tree.Repository.Ref != source.Ref {
		return nil, errors.New("rules:exists repository tree does not match the requested commit")
	}
	index := &repositoryIndex{paths: make([]repositoryPath, 0, len(tree.Entries)), matches: make(map[string]bool)}
	for _, entry := range tree.Entries {
		index.paths = append(index.paths, repositoryPath{name: entry.Path, directory: entry.Directory})
	}
	encoded, err := json.Marshal(tree.Entries)
	if err != nil {
		return nil, err
	}
	identity := "gitlab-tree://" + tree.Repository.Host + "/" + tree.Repository.Project + "@" + tree.Repository.Ref
	if loader.sources == nil {
		loader.sources = make(map[string]engine.Source)
	}
	loader.sources[identity] = engine.Source{Identity: identity, Digest: sourceDigest(encoded)}
	loader.globChecks.ScaleForEntries(len(index.paths))
	if loader.ruleTrees == nil {
		loader.ruleTrees = make(map[RepositoryContext]*repositoryIndex)
	}
	loader.ruleTrees[source], loader.ruleTrees[tree.Repository] = index, index
	return index, nil
}
