package cli

import (
	"context"
	"encoding/hex"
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
	source        string
	tree          string
	commit        string
	branch        string
	defaultBranch string
	// project is the source repository's origin project path.
	project  string
	changed  []string
	gitlinks []snapshotGitlink
}

func snapshotGit(ctx context.Context, dir string, extra []string, args ...string) (string, error) {
	return snapshotGitWithDiagnostics(ctx, dir, extra, nil, args...)
}

func snapshotGitWithDiagnostics(ctx context.Context, dir string, extra []string, diagnostics io.Writer, args ...string) (string, error) {
	var output boundedGitOutput
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	for _, env := range gitContextEnvironment() {
		name, _, _ := strings.Cut(env, "=")
		switch name {
		case "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS", "GIT_TEMPLATE_DIR", "GIT_NO_LAZY_FETCH":
		default:
			cmd.Env = append(cmd.Env, env)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_NO_LAZY_FETCH=1")
	cmd.Env = append(cmd.Env, extra...)
	cmd.Stdout = &output
	cmd.Stderr = diagnostics
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], errors.Join(ctx.Err(), err))
	}
	return output.buffer.String(), nil
}

func copySnapshotIndexFile(source, destination string) error {
	original, err := os.Open(source)
	if err != nil {
		return err
	}
	copyFile, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.Join(err, original.Close())
	}
	_, copyErr := io.Copy(copyFile, original)
	return errors.Join(copyErr, copyFile.Close(), original.Close())
}

// Git reports the exact base it could not open when reading a split index.
// Only use its validated basename, with paths resolved from the source repo.
func missingSplitIndexBase(diagnostics string) string {
	for line := range strings.SplitSeq(diagnostics, "\n") {
		marker := strings.LastIndex(line, ": index file open failed")
		if marker < 0 {
			continue
		}
		filename := line[:marker]
		basename := filename[strings.LastIndexAny(filename, "/\\")+1:]
		oid, found := strings.CutPrefix(basename, "sharedindex.")
		if found && (len(oid) == 40 || len(oid) == 64) {
			if _, err := hex.DecodeString(oid); err == nil {
				return basename
			}
		}
	}
	return ""
}

func writeSnapshotIndexTree(ctx context.Context, source, repo, originalIndex, index string) (string, error) {
	indexEnv := []string{"GIT_INDEX_FILE=" + index}
	var diagnostics boundedGitOutput
	tree, err := snapshotGitWithDiagnostics(ctx, repo, append(indexEnv, "LC_ALL=C"), &diagnostics, "write-tree")
	if err == nil || ctx.Err() != nil {
		return tree, err
	}
	base := missingSplitIndexBase(diagnostics.buffer.String())
	if base == "" {
		return "", err
	}
	gitDir, err := snapshotGit(ctx, source, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	// Git looks in the repository's Git directory, then beside an inherited
	// index. Copy by name so neither directory needs to be listed. Reading the
	// original through Git instead would refresh the base's timestamp.
	repoBase := filepath.Join(strings.TrimSuffix(gitDir, "\n"), base)
	destination := filepath.Join(repo, ".git", base)
	err = copySnapshotIndexFile(repoBase, destination)
	indexBase := filepath.Join(filepath.Dir(originalIndex), base)
	if errors.Is(err, os.ErrNotExist) && indexBase != repoBase {
		err = copySnapshotIndexFile(indexBase, destination)
	}
	if err != nil {
		return "", fmt.Errorf("copy Git split index base: %w", err)
	}
	return snapshotGit(ctx, repo, indexEnv, "write-tree")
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
	if err := validateGitRevision(ref); err != nil {
		return gitSnapshot{}, fmt.Errorf("resolve Git snapshot commit: %w", err)
	}
	commit, err := snapshotGit(ctx, source, nil, "rev-parse", "--verify", ref+"^{commit}")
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
	project := ""
	if origin, err := snapshotGit(ctx, source, nil, "config", "--get", "remote.origin.url"); err == nil {
		project = originProjectPath(origin)
	} else if ctx.Err() != nil {
		return gitSnapshot{}, ctx.Err()
	}
	branch := ""
	if staged {
		if symbolic, err := snapshotGit(ctx, source, nil, "symbolic-ref", "--quiet", "HEAD"); err == nil && strings.HasPrefix(symbolic, "refs/heads/") {
			branch = strings.TrimSuffix(symbolic, "\n")
			if commit != "" {
				current, err := snapshotGit(ctx, source, nil, "rev-parse", "--verify", branch+"^{commit}")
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
			originalIndex, err = snapshotGit(ctx, source, nil, "rev-parse", "--git-path", "index")
			if err == nil {
				originalIndex, err = gitAbsolutePath(source, originalIndex)
			}
		}
		if err != nil {
			return gitSnapshot{}, err
		}
		index := filepath.Join(temp, "index")
		if err := copySnapshotIndexFile(originalIndex, index); err != nil {
			return gitSnapshot{}, fmt.Errorf("copy staging index: %w", err)
		}
		tree, err = writeSnapshotIndexTree(ctx, source, repo, originalIndex, index)
		if err != nil {
			return gitSnapshot{}, fmt.Errorf("snapshot staging index: %w", err)
		}
		tree = strings.TrimSpace(tree)
		// Compare the frozen staged tree against the frozen HEAD.
		var paths string
		if commit == "" {
			paths, err = snapshotGit(ctx, repo, nil, "ls-tree", "-r", "--name-only", "-z", tree)
		} else {
			paths, err = snapshotGit(ctx, repo, nil, "diff-tree", "--no-commit-id", "--name-only", "--no-renames", "-r", "-z", commit, tree, "--")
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
	if _, err := snapshotGit(ctx, repo, nil, "checkout-index", "--all"); err != nil {
		return gitSnapshot{}, err
	}
	gitlinks, err := snapshotGitlinks(ctx, repo)
	if err != nil {
		return gitSnapshot{}, err
	}
	return gitSnapshot{root: repo, source: source, tree: tree + ":" + commit, commit: commit, branch: branch, defaultBranch: defaultBranch, project: project, changed: changed, gitlinks: gitlinks}, nil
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
		if !request.projectKnown {
			for _, key := range projectVariableNames {
				delete(variables, key)
			}
			for key, value := range projectVariables(snapshot.project) {
				variables[key] = value
			}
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
