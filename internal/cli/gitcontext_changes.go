package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/azinke/nodra/pkg/engine"
)

const maxLocalComparisons = 32

// localChanges resolves and reuses the Git tree comparisons that rules
// actually evaluate. Workflows without changes rules incur no diff work.
func localChanges(ctx context.Context, dir string, invocation engine.InvocationContext, supplied, predefined map[string]string, workingTree bool) func(string) (engine.ChangeSet, error) {
	event := invocation.Event
	if event == "" {
		event = predefined["CI_PIPELINE_SOURCE"]
	}
	if value, exists := supplied["CI_PIPELINE_SOURCE"]; exists {
		event = value
	}
	var mu sync.Mutex
	type comparison struct {
		set engine.ChangeSet
		err error
	}
	sets := make(map[string]comparison)
	return func(ref string) (engine.ChangeSet, error) {
		mu.Lock()
		defer mu.Unlock()
		if stored, exists := sets[ref]; exists {
			return stored.set, stored.err
		}
		if len(sets) >= maxLocalComparisons {
			return engine.ChangeSet{}, errors.New("workflow has too many distinct local Git comparisons")
		}
		callCtx, cancel := context.WithTimeout(ctx, gitContextTimeout)
		defer cancel()
		set, err := resolveLocalChanges(callCtx, dir, ref, event, supplied, predefined, workingTree)
		sets[ref] = comparison{set: set, err: err}
		return set, err
	}
}

func resolveLocalChanges(ctx context.Context, dir, ref, event string, supplied, predefined map[string]string, workingTree bool) (engine.ChangeSet, error) {
	resolve := func(revision string) (string, error) {
		if revision == "" || len(revision) > 1024 || strings.ContainsRune(revision, 0) {
			return "", errors.New("invalid comparison ref")
		}
		value, err := localContextGit(ctx, dir, "rev-parse", "--verify", "--quiet", "--end-of-options", revision+"^{commit}")
		return strings.TrimSpace(value), err
	}
	variable := func(name string) string {
		if value, exists := supplied[name]; exists {
			return value
		}
		return predefined[name]
	}
	if ref == "" {
		switch {
		case event == "merge_request_event":
			return engine.ChangeSet{}, errors.New("rules:changes for a merge request requires --mr or explicit changed paths")
		case event != "" && event != "push", variable("CI_COMMIT_TAG") != "":
			return engine.ChangeSet{All: true}, nil
		}
	}
	commit := predefined["CI_COMMIT_SHA"]
	if commit == "" {
		if ref != "" {
			return engine.ChangeSet{}, fmt.Errorf("rules:changes compare_to %q requires explicit diff context when local Git history is unavailable", ref)
		}
		return engine.ChangeSet{}, errors.New("rules:changes requires explicit changed-path context when local Git history is unavailable")
	}
	var base string
	if ref != "" {
		var err error
		base, err = resolve(ref)
		if err != nil {
			return engine.ChangeSet{}, fmt.Errorf("resolve rules:changes comparison ref %q: %w", ref, err)
		}
	} else if before, supplied := supplied["CI_COMMIT_BEFORE_SHA"]; supplied {
		if before == beforeSHA || before == strings.Repeat("0", 64) {
			return engine.ChangeSet{All: true}, nil
		}
		var err error
		base, err = resolve(before)
		if err != nil {
			return engine.ChangeSet{}, fmt.Errorf("resolve CI_COMMIT_BEFORE_SHA: %w", err)
		}
	} else {
		if branch := variable("CI_COMMIT_BRANCH"); branch != "" {
			localRef := "refs/heads/" + branch
			if tracked, err := localContextGit(ctx, dir, "for-each-ref", "--count=1", "--format=%(refname)%00%(upstream)", localRef); err == nil {
				name, upstream, _ := strings.Cut(strings.TrimSpace(tracked), "\x00")
				if name == localRef && upstream != "" {
					base, _ = resolve(upstream)
				}
			}
			if base == "" {
				base, _ = resolve("refs/remotes/origin/" + branch)
			}
		}
		if base == "" {
			var err error
			base, err = resolve(commit + "^1")
			if err != nil {
				raw, readErr := localContextGit(ctx, dir, "cat-file", "commit", commit)
				header, _, _ := strings.Cut(raw, "\n\n")
				if readErr == nil && !strings.Contains(header, "\nparent ") {
					return engine.ChangeSet{All: true}, nil
				}
				return engine.ChangeSet{}, fmt.Errorf("rules:changes needs the previous Git commit: %w", err)
			}
		}
	}
	var dirty []string
	if workingTree {
		if head, err := resolve("HEAD"); err == nil && head == commit {
			dirty, err = localWorkingPaths(ctx, dir)
			if err != nil {
				return engine.ChangeSet{}, err
			}
		}
	}
	paths, err := localDiffPaths(ctx, dir, base, commit, dirty)
	return engine.ChangeSet{Paths: paths}, err
}
