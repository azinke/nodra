package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/azinke/nodra/internal/runnerpool"
	"github.com/azinke/nodra/pkg/engine"
)

func (app *application) localRunCoordination(ctx context.Context, workspace string, overrides engine.SupersessionContext) (*engine.Coordinator, string, engine.SupersessionContext, error) {
	scope, supersession, err := localProjectCoordination(ctx, workspace, overrides)
	if err != nil {
		return nil, "", supersession, err
	}
	if runtime.GOOS != "linux" {
		return engine.NewCoordinator(), scope, supersession, nil
	}
	state, err := app.runnerStateRoot()
	if err != nil {
		return nil, "", supersession, err
	}
	external, err := runnerpool.NewCoordination(state)
	if err != nil {
		return nil, "", supersession, err
	}
	return engine.NewCoordinatorWithExternal(external), scope, supersession, nil
}

// localProjectCoordination derives names from the real source checkout without
// touching coordination state. Mapped projects and standalone runs share it;
// attempt snapshots, remote URLs and workflow project variables are not scopes.
func localProjectCoordination(ctx context.Context, workspace string, overrides engine.SupersessionContext) (string, engine.SupersessionContext, error) {
	ctx, cancel := context.WithTimeout(ctx, gitContextTimeout)
	defer cancel()
	root, err := filepath.Abs(workspace)
	if err != nil {
		return "", overrides, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", overrides, fmt.Errorf("resolve local coordination project: %w", err)
	}
	common, gitErr := localContextGit(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if gitErr == nil {
		root, err = filepath.EvalSymlinks(strings.TrimSpace(common))
		if err != nil {
			return "", overrides, fmt.Errorf("resolve local Git project: %w", err)
		}
		revision := overrides.Commit
		if revision == "" {
			revision = overrides.Ref
		}
		if revision == "" {
			revision = "HEAD"
		}
		commit, err := localContextGit(ctx, workspace, "rev-parse", "--verify", "--quiet", "--end-of-options", revision+"^{commit}")
		if err != nil {
			// A repository with an unborn HEAD still has a stable scope
			// for resource groups, but cannot advertise a newer commit.
			if overrides.Ref == "" && overrides.Commit == "" && !overrides.NewCommit && ctx.Err() == nil {
				if head, headErr := localContextGit(ctx, workspace, "symbolic-ref", "--quiet", "HEAD"); headErr == nil && strings.HasPrefix(head, "refs/heads/") {
					return "local-project:" + root, overrides, nil
				}
			}
			return "", overrides, fmt.Errorf("derive coordination commit: %w", err)
		}
		overrides.Commit = strings.TrimSpace(commit)
		if overrides.Ref == "" {
			// A pinned non-HEAD commit does not describe the checked-out branch.
			overrides.Ref = "detached:" + overrides.Commit
			head, headErr := localContextGit(ctx, workspace, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
			if headErr == nil && strings.TrimSpace(head) == overrides.Commit {
				ref, err := localContextGit(ctx, workspace, "symbolic-ref", "--quiet", "HEAD")
				if err == nil {
					overrides.Ref = strings.TrimSpace(ref)
				}
			}
		} else {
			ref, err := localContextGit(ctx, workspace, "rev-parse", "--symbolic-full-name", "--verify", "--end-of-options", overrides.Ref)
			if err == nil && strings.HasPrefix(strings.TrimSpace(ref), "refs/") {
				overrides.Ref = strings.TrimSpace(ref)
			}
		}
	} else {
		if ctx.Err() != nil {
			return "", overrides, ctx.Err()
		}
		if overrides.NewCommit && (overrides.Ref == "" || overrides.Commit == "") {
			return "", overrides, errors.New("new-commit cancellation outside Git requires explicit ref and commit")
		}
		if (overrides.Ref == "") != (overrides.Commit == "") {
			overrides.Ref, overrides.Commit = "", ""
		}
		if overrides.Commit != "" {
			hash, err := hex.DecodeString(overrides.Commit)
			if err != nil || len(hash) != 20 && len(hash) != 32 {
				return "", overrides, errors.New("coordination commit override must be a full Git object ID, not a run ID")
			}
			overrides.Commit = strings.ToLower(overrides.Commit)
		}
	}
	if err := ctx.Err(); err != nil {
		return "", overrides, err
	}
	return "local-project:" + root, overrides, nil
}
