package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/engine"
)

type gitSnapshot struct {
	root          string
	tree          string
	commit        string
	branch        string
	defaultBranch string
	changed       []string
}

func snapshotGit(ctx context.Context, dir string, extra []string, args ...string) (string, error) {
	var output boundedGitOutput
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	for _, env := range gitContextEnvironment() {
		name, _, _ := strings.Cut(env, "=")
		switch name {
		case "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS", "GIT_TEMPLATE_DIR":
		default:
			cmd.Env = append(cmd.Env, env)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
	cmd.Env = append(cmd.Env, extra...)
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], errors.Join(ctx.Err(), err))
	}
	return output.buffer.String(), nil
}

func newGitSnapshot(ctx context.Context, source, ref string, staged bool) (_ gitSnapshot, resultErr error) {
	top, err := snapshotGit(ctx, source, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return gitSnapshot{}, err
	}
	top = strings.TrimSuffix(top, "\n")
	source, err = filepath.EvalSymlinks(source)
	if err != nil {
		return gitSnapshot{}, err
	}
	top, err = filepath.EvalSymlinks(top)
	if err != nil || source != top {
		return gitSnapshot{}, errors.New("Git snapshot execution requires the repository root as the workspace")
	}
	if staged {
		ref = "HEAD"
	}
	commit, err := snapshotGit(ctx, source, nil, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil && (!staged || ctx.Err() != nil) {
		return gitSnapshot{}, fmt.Errorf("resolve Git snapshot commit: %w", err)
	}
	commit = strings.TrimSpace(commit)
	defaultBranch := ""
	if symbolic, err := snapshotGit(ctx, source, nil, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil {
		if name, ok := strings.CutPrefix(strings.TrimSuffix(symbolic, "\n"), "refs/remotes/origin/"); ok {
			defaultBranch = name
		}
	} else if ctx.Err() != nil {
		return gitSnapshot{}, ctx.Err()
	}
	branch := ""
	if staged {
		if symbolic, err := snapshotGit(ctx, source, nil, "symbolic-ref", "--quiet", "HEAD"); err == nil && strings.HasPrefix(symbolic, "refs/heads/") {
			branch = strings.TrimSuffix(symbolic, "\n")
			if commit != "" {
				current, err := snapshotGit(ctx, source, nil, "rev-parse", "--verify", "--end-of-options", branch+"^{commit}")
				if err != nil || strings.TrimSpace(current) != commit {
					return gitSnapshot{}, errors.New("Git HEAD changed while freezing staged context; retry the run")
				}
			}
		} else if ctx.Err() != nil {
			return gitSnapshot{}, ctx.Err()
		}
	}
	temp, err := os.MkdirTemp("", "nod-source-")
	if err != nil {
		return gitSnapshot{}, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, os.RemoveAll(temp))
		}
	}()
	resolvedTemp, err := filepath.EvalSymlinks(temp)
	if err != nil {
		return gitSnapshot{}, fmt.Errorf("resolve snapshot directory: %w", err)
	}
	temp = resolvedTemp
	repo := filepath.Join(temp, "tree")
	if _, err := snapshotGit(ctx, temp, nil, "clone", "--quiet", "--shared", "--no-checkout", "--template=", "--", source, repo); err != nil {
		return gitSnapshot{}, err
	}
	tree := commit
	var changed []string
	if staged {
		// Hooks such as git commit --only use a temporary index. Preserve that
		// explicit input here, before running commands against the isolated clone.
		// Relative inherited paths are relative to the invoking process cwd.
		originalIndex, inherited := os.LookupEnv("GIT_INDEX_FILE")
		if inherited {
			if originalIndex == "" {
				return gitSnapshot{}, errors.New("inherited GIT_INDEX_FILE is empty")
			}
			originalIndex, err = filepath.Abs(originalIndex)
		} else {
			originalIndex, err = snapshotGit(ctx, source, nil, "rev-parse", "--path-format=absolute", "--git-path", "index")
			originalIndex = strings.TrimSuffix(originalIndex, "\n")
		}
		if err != nil {
			return gitSnapshot{}, err
		}
		index := filepath.Join(temp, "index")
		original, err := os.Open(originalIndex)
		if err != nil {
			return gitSnapshot{}, fmt.Errorf("read staging index: %w", err)
		}
		copyIndex, err := os.OpenFile(index, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			_ = original.Close()
			return gitSnapshot{}, err
		}
		_, copyErr := io.Copy(copyIndex, original)
		if err := errors.Join(copyErr, copyIndex.Close(), original.Close()); err != nil {
			return gitSnapshot{}, err
		}
		indexEnv := []string{"GIT_INDEX_FILE=" + index}
		tree, err = snapshotGit(ctx, source, indexEnv, "write-tree")
		if err != nil {
			return gitSnapshot{}, fmt.Errorf("snapshot staging index: %w", err)
		}
		tree = strings.TrimSpace(tree)
		// Compare the frozen staged tree against the frozen HEAD.
		var paths string
		if commit == "" {
			paths, err = snapshotGit(ctx, source, nil, "ls-tree", "-r", "--name-only", "-z", tree)
		} else {
			paths, err = snapshotGit(ctx, source, nil, "diff-tree", "--no-commit-id", "--name-only", "--no-renames", "-r", "-z", commit, tree, "--")
		}
		if err != nil {
			return gitSnapshot{}, err
		}
		changed, err = appendGitPaths([]string{}, paths)
		if err != nil {
			return gitSnapshot{}, err
		}
	}
	if branch != "" {
		if _, err := snapshotGit(ctx, repo, nil, "symbolic-ref", "HEAD", branch); err != nil {
			return gitSnapshot{}, err
		}
		if commit != "" {
			if _, err := snapshotGit(ctx, repo, nil, "update-ref", branch, commit); err != nil {
				return gitSnapshot{}, err
			}
		}
	} else if commit != "" {
		if _, err := snapshotGit(ctx, repo, nil, "update-ref", "--no-deref", "HEAD", commit); err != nil {
			return gitSnapshot{}, err
		}
	}
	if _, err := snapshotGit(ctx, repo, nil, "read-tree", tree); err != nil {
		return gitSnapshot{}, err
	}
	entries, err := snapshotGit(ctx, repo, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return gitSnapshot{}, err
	}
	for entry := range strings.SplitSeq(entries, "\x00") {
		if strings.HasPrefix(entry, "160000 ") {
			return gitSnapshot{}, errors.New("Git snapshot execution does not support submodules")
		}
	}
	if _, err := snapshotGit(ctx, repo, nil, "checkout-index", "--all"); err != nil {
		return gitSnapshot{}, err
	}
	return gitSnapshot{root: repo, tree: tree + ":" + commit, commit: commit, branch: branch, defaultBranch: defaultBranch, changed: changed}, nil
}

func snapshotSettings(s settings.Settings, snapshot gitSnapshot) (settings.Settings, error) {
	file, err := filepath.Rel(s.Workspace, s.File)
	if err != nil || !filepath.IsLocal(file) {
		return s, errors.New("Git snapshot execution requires the workflow file inside the workspace")
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(snapshot.root, file))
	if err != nil {
		return s, fmt.Errorf("resolve snapshot workflow: %w", err)
	}
	inside, err := filepath.Rel(snapshot.root, resolved)
	if err != nil || !filepath.IsLocal(inside) {
		return s, errors.New("Git snapshot workflow resolves outside the frozen workspace")
	}
	s.File = resolved
	s.Workspace = snapshot.root
	s.WorkspaceSeed = "git"
	return s, nil
}

// contextVariables preserves the staged branch even before its first commit.
// Commit snapshots stay detached; caller-supplied identity retains precedence.
func (snapshot gitSnapshot) contextVariables(ctx context.Context, request gitContextRequest) map[string]string {
	variables := gitContextVariables(ctx, request)
	if snapshot.root != "" {
		delete(variables, "CI_DEFAULT_BRANCH")
		if snapshot.defaultBranch != "" {
			variables["CI_DEFAULT_BRANCH"] = snapshot.defaultBranch
		}
	}
	if snapshot.branch != "" && snapshot.commit == "" && !request.refKnown && request.sha == "" && request.kind != "tag" && !request.mergeRequest {
		branch := strings.TrimPrefix(snapshot.branch, "refs/heads/")
		variables["CI_COMMIT_REF_NAME"] = branch
		variables["CI_COMMIT_BRANCH"] = branch
	}
	return variables
}

func (snapshot gitSnapshot) rebaseSources(sources []engine.Source, original string) []engine.Source {
	rebased := append([]engine.Source(nil), sources...)
	for index, item := range rebased {
		rel, err := filepath.Rel(snapshot.root, item.Identity)
		if err == nil && filepath.IsLocal(rel) {
			rebased[index].Identity = filepath.Join(original, rel)
		}
	}
	return rebased
}
