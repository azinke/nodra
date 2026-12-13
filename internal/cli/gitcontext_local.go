package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/azinke/nodra/pkg/pathglob"
)

const maxGitContextBytes = 16 << 20

func gitContextEnvironment() []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); !gitRepositoryEnv[name] {
			env = append(env, entry)
		}
	}
	return append(env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1")
}

type boundedGitOutput struct {
	buffer bytes.Buffer
}

func (output *boundedGitOutput) Write(data []byte) (int, error) {
	if len(data) > maxGitContextBytes-output.buffer.Len() {
		return 0, errors.New("local Git context exceeds its output limit")
	}
	return output.buffer.Write(data)
}

func localContextGit(ctx context.Context, dir string, args ...string) (string, error) {
	var output boundedGitOutput
	command := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	command.Env = gitContextEnvironment()
	command.Stdout = &output
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("local Git %s: %w", args[0], err)
	}
	return output.buffer.String(), nil
}

func gitAbsolutePath(dir, output string) (string, error) {
	path := strings.TrimSuffix(output, "\n")
	if path == "" {
		return "", errors.New("Git returned an empty path")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	return filepath.Abs(path)
}

func validateGitRevision(revision string) error {
	// Older Git versions lack rev-parse --end-of-options.
	if revision == "" || strings.HasPrefix(revision, "-") || strings.ContainsRune(revision, 0) {
		return errors.New("invalid Git revision")
	}
	return nil
}

func localGitCommit(ctx context.Context, dir, revision string) (string, error) {
	if err := validateGitRevision(revision); err != nil {
		return "", err
	}
	return localContextGit(ctx, dir, "rev-parse", "--verify", "--quiet", revision+"^{commit}")
}

func requireCleanWorkspace(ctx context.Context, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, gitContextTimeout)
	defer cancel()
	inside, err := localContextGit(ctx, dir, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		return fmt.Errorf("--require-clean requires a Git working tree at %q: %w", dir, errors.Join(err, ctx.Err()))
	}
	if strings.TrimSpace(inside) != "true" {
		return fmt.Errorf("--require-clean requires a Git working tree at %q", dir)
	}
	if _, err := localGitCommit(ctx, dir, "HEAD"); err != nil {
		return fmt.Errorf("--require-clean requires a committed HEAD at %q: %w", dir, errors.Join(err, ctx.Err()))
	}
	status, err := localContextGit(ctx, dir, "-c", "core.fsmonitor=false", "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return fmt.Errorf("--require-clean could not inspect %q: %w", dir, errors.Join(err, ctx.Err()))
	}
	if status != "" {
		return fmt.Errorf("--require-clean: %q has staged, unstaged or untracked non-ignored files; commit changes or remove/ignore untracked files before running", dir)
	}
	return nil
}

// localGitFileCommits receives the compiler's source checkout, not an attempt
// snapshot (which need not contain .git).
func localGitFileCommits(ctx context.Context, dir string, patterns []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitContextTimeout)
	defer cancel()
	if _, err := localContextGit(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil {
		return nil, fmt.Errorf("cache:key:files_commits requires local Git history: %w", err)
	}
	output, err := localContextGit(ctx, dir, "ls-tree", "-r", "-z", "--name-only", "HEAD", "--")
	if err != nil {
		return nil, fmt.Errorf("inspect cache history: %w", err)
	}
	tracked, err := appendGitPaths(nil, output)
	if err != nil {
		return nil, err
	}
	var paths []string
	checks := &pathglob.Budget{}
	checks.ScaleForEntries(len(tracked))
	for _, pattern := range patterns {
		glob, err := pathglob.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("cache:key:files_commits: %w", err)
		}
		for _, path := range tracked {
			match, err := glob.Match(path, checks)
			if err != nil {
				return nil, err
			}
			if match {
				info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(path)))
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return nil, fmt.Errorf("inspect cache history file: %w", err)
				}
				if info.Mode().IsRegular() {
					paths = append(paths, path)
				}
			}
		}
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	if len(paths) == 0 {
		return nil, nil
	}
	shallow, err := localContextGit(ctx, dir, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return nil, fmt.Errorf("inspect cache history depth: %w", err)
	}
	commits := make([]string, 0, len(paths))
	for _, path := range paths {
		// Literal pathspecs prevent a filename from becoming a Git pattern.
		output, err := localContextGit(ctx, dir, "--literal-pathspecs", "log", "-1", "--format=%H %P", "HEAD", "--", path)
		if err != nil {
			return nil, fmt.Errorf("read cache history: %w", err)
		}
		fields := strings.Fields(output)
		if len(fields) == 0 {
			continue
		}
		commit := fields[0]
		if strings.TrimSpace(shallow) == "true" && len(fields) == 1 {
			raw, err := localContextGit(ctx, dir, "cat-file", "commit", commit)
			if err != nil {
				return nil, fmt.Errorf("inspect shallow cache history: %w", err)
			}
			header, _, _ := strings.Cut(raw, "\n\n")
			if strings.Contains(header, "\nparent ") {
				return nil, fmt.Errorf("cache:key:files_commits history for %q reaches a shallow boundary; full local history is required", path)
			}
		}
		commits = append(commits, commit)
	}
	return commits, nil
}
