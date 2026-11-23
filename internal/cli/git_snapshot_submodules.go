package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/fsroot"
	"github.com/azinke/nodra/pkg/workspace"
)

const maxSnapshotSubmodules = 128
const maxSnapshotSubmoduleDepth = 8

type submoduleStrategy string

const (
	submodulesNone      submoduleStrategy = "none"
	submodulesNormal    submoduleStrategy = "normal"
	submodulesRecursive submoduleStrategy = "recursive"
)

type snapshotSources struct {
	base   engine.SourcePreparer
	seeds  *snapshotSubmoduleSeeds
	gitlab bool
}

func (sources snapshotSources) PrepareSources(ctx context.Context, request engine.JobInvocation, output engine.JobOutput) error {
	strategy := submodulesRecursive
	if sources.gitlab {
		strategy = submodulesNone
	}
	if value := request.Job.Action.Env["GIT_SUBMODULE_STRATEGY"]; value != "" {
		strategy = submoduleStrategy(value)
	}
	if strategy != submodulesNone && strategy != submodulesNormal && strategy != submodulesRecursive {
		return fmt.Errorf("GIT_SUBMODULE_STRATEGY must be none, normal, or recursive, got %q", strategy)
	}
	if err := sources.base.PrepareSources(ctx, request, output); err != nil || strategy == submodulesNone {
		return err
	}
	return sources.seeds.prepare(ctx, request.Workspace, strategy)
}

type snapshotGitlink struct {
	name string
	oid  string
}

type snapshotSubmoduleSeeds struct {
	ctx      context.Context
	cancel   context.CancelFunc
	snapshot gitSnapshot
	remote   submoduleRemote
	mu       sync.Mutex
	workers  sync.WaitGroup
	seeds    map[submoduleStrategy]*snapshotSubmoduleSeed
}

type snapshotSubmoduleSeed struct {
	done chan struct{}
	path string
	err  error
}

func newSnapshotSubmoduleSeeds(ctx context.Context, snapshot gitSnapshot, remote submoduleRemote) *snapshotSubmoduleSeeds {
	ctx, cancel := context.WithCancel(ctx)
	return &snapshotSubmoduleSeeds{ctx: ctx, cancel: cancel, snapshot: snapshot, remote: remote, seeds: make(map[submoduleStrategy]*snapshotSubmoduleSeed)}
}

func (seeds *snapshotSubmoduleSeeds) Close() {
	seeds.mu.Lock()
	seeds.cancel()
	seeds.mu.Unlock()
	seeds.workers.Wait()
}

func (seeds *snapshotSubmoduleSeeds) seed(ctx context.Context, strategy submoduleStrategy) (string, error) {
	seeds.mu.Lock()
	if err := seeds.ctx.Err(); err != nil {
		seeds.mu.Unlock()
		return "", err
	}
	seed := seeds.seeds[strategy]
	if seed == nil {
		seed = &snapshotSubmoduleSeed{done: make(chan struct{})}
		seeds.seeds[strategy] = seed
		seeds.workers.Add(1)
		// A job can stop waiting without canceling the shared source materialization.
		go func() {
			defer seeds.workers.Done()
			defer close(seed.done)
			seed.path, seed.err = seeds.build(strategy)
		}()
	}
	seeds.mu.Unlock()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-seed.done:
		return seed.path, seed.err
	}
}

func (seeds *snapshotSubmoduleSeeds) build(strategy submoduleStrategy) (_ string, resultErr error) {
	snapshot := seeds.snapshot
	staging, err := os.MkdirTemp(filepath.Dir(snapshot.root), "submodules-")
	if err != nil {
		return "", err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, os.RemoveAll(staging))
		}
	}()
	raw, contents := filepath.Join(staging, "repos"), filepath.Join(staging, "files")
	for _, dir := range []string{raw, contents} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return "", err
		}
	}
	if err := seeds.remote.materialize(seeds.ctx, snapshot.source, snapshot.root, raw, snapshot.gitlinks, strategy, 0, new(int)); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(contents)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	for _, link := range snapshot.gitlinks {
		if err := prepareSubmoduleParent(root, link.name); err != nil {
			return "", err
		}
		relative := filepath.FromSlash(link.name)
		if err := workspace.CopyGitTree(seeds.ctx, filepath.Join(raw, relative), filepath.Join(contents, relative)); err != nil {
			return "", fmt.Errorf("prepare pinned submodule %q: %w", link.name, err)
		}
	}
	return contents, os.RemoveAll(raw)
}

func (seeds *snapshotSubmoduleSeeds) prepare(ctx context.Context, destination string, strategy submoduleStrategy) (resultErr error) {
	if len(seeds.snapshot.gitlinks) == 0 {
		return nil
	}
	staging, err := seeds.seed(ctx, strategy)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	for _, link := range seeds.snapshot.gitlinks {
		if err := prepareSubmoduleParent(root, link.name); err != nil {
			return err
		}
		relative := filepath.FromSlash(link.name)
		if err := workspace.CopySourceTree(ctx, filepath.Join(staging, relative), filepath.Join(destination, relative)); err != nil {
			return fmt.Errorf("materialize submodule %q in attempt: %w", link.name, err)
		}
	}
	return nil
}

func prepareSubmoduleParent(root *os.Root, name string) error {
	parts := strings.Split(name, "/")
	for end := 1; end < len(parts); end++ {
		parent := filepath.FromSlash(strings.Join(parts[:end], "/"))
		if err := root.Mkdir(parent, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		info, err := root.Lstat(parent)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("submodule parent %q must be a real directory", parent)
		}
	}
	return nil
}

func snapshotGitlinks(ctx context.Context, frozen string) ([]snapshotGitlink, error) {
	entries, err := snapshotGit(ctx, frozen, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var links []snapshotGitlink
	for entry := range strings.SplitSeq(entries, "\x00") {
		if !strings.HasPrefix(entry, "160000 ") {
			continue
		}
		metadata, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(metadata)
		if !ok || len(fields) != 3 || fields[2] != "0" || !fsroot.ValidName(name) || !filepath.IsLocal(filepath.FromSlash(name)) {
			return nil, errors.New("invalid submodule entry in frozen Git tree")
		}
		oid := fields[1]
		if _, err := hex.DecodeString(oid); err != nil || len(oid) != 40 && len(oid) != 64 {
			return nil, errors.New("invalid submodule object ID in frozen Git tree")
		}
		links = append(links, snapshotGitlink{name: name, oid: oid})
	}
	return links, nil
}

// materialize checks out exactly the selected gitlink commits. Metadata is
// read from the frozen parent, while local object lookup uses the original.
func (remote submoduleRemote) materialize(ctx context.Context, source, frozen, destination string, links []snapshotGitlink, strategy submoduleStrategy, depth int, count *int) (resultErr error) {
	if len(links) == 0 {
		return nil
	}
	if len(links) > maxSnapshotSubmodules-*count || depth >= maxSnapshotSubmoduleDepth {
		return errors.New("snapshot exceeds its Git submodule count or nesting limit")
	}
	*count += len(links)
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	for _, link := range links {
		name, oid := link.name, link.oid
		if err := prepareSubmoduleParent(root, name); err != nil {
			return err
		}
		rel := filepath.FromSlash(name)
		target := filepath.Join(destination, rel)
		if info, err := root.Lstat(rel); err == nil && !info.IsDir() || err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("submodule destination %q must be a real directory or absent", name)
		}
		local := localSubmodule(ctx, source, rel, oid)
		if err := ctx.Err(); err != nil {
			return err
		}
		if local == "" {
			if err := remote.fetch(ctx, frozen, name, oid, target); err != nil {
				return err
			}
		} else if _, err := snapshotGit(ctx, destination, nil, "clone", "--quiet", "--shared", "--no-checkout", "--template=", "--", local, target); err != nil {
			return fmt.Errorf("freeze submodule %q: %w", name, err)
		}
		for _, args := range [][]string{
			{"update-ref", "--no-deref", "HEAD", oid},
			{"read-tree", oid},
			{"checkout-index", "--all"},
		} {
			if _, err := snapshotGit(ctx, target, nil, args...); err != nil {
				return fmt.Errorf("checkout pinned submodule %q: %w", name, err)
			}
		}
		if strategy == submodulesRecursive {
			children, err := snapshotGitlinks(ctx, target)
			if err != nil {
				return err
			}
			if err := remote.materialize(ctx, local, target, target, children, strategy, depth+1, count); err != nil {
				return err
			}
		}
	}
	return nil
}

func localSubmodule(ctx context.Context, source, relative, oid string) string {
	if source == "" {
		return ""
	}
	origin := filepath.Join(source, relative)
	resolved, err := filepath.EvalSymlinks(origin)
	if err != nil || resolved != origin {
		return ""
	}
	if info, err := os.Lstat(filepath.Join(origin, ".git")); err != nil || !info.IsDir() && !info.Mode().IsRegular() {
		return ""
	}
	if _, err := snapshotGit(ctx, origin, nil, "cat-file", "-e", oid+"^{commit}"); err != nil {
		return ""
	}
	return origin
}
