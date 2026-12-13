package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func localCoordinationDirectory(t *testing.T) string {
	t.Helper()
	path, err := os.MkdirTemp(".", ".coordination-test-")
	if err != nil {
		t.Fatal(err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(path) })
	return path
}

func TestLocalGitCompatibilityWithoutNewRevParseOptions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX Git command shim")
	}
	dir, git, write := mrRepository(t)
	write(".gitlab-ci.yml", "job:\n  script: echo git-compatibility\n")
	git("add", ".gitlab-ci.yml")
	git("commit", "--quiet", "-m", "workflow")
	commit := git("rev-parse", "HEAD")
	linked := filepath.Join(t.TempDir(), "linked checkout")
	git("worktree", "add", "--quiet", "-b", "linked", linked, "HEAD")

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	const shim = `#!/bin/sh
for arg do
  case "$arg" in
    --path-format=*|--end-of-options) exit 99 ;;
  esac
done
exec "$NODRA_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NODRA_TEST_GIT", gitPath)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	scope, supersession, err := localProjectCoordination(t.Context(), dir, engine.SupersessionContext{})
	if err != nil || supersession.Commit != commit {
		t.Fatalf("repository coordination: %q %#v %v", scope, supersession, err)
	}
	linkedScope, linkedContext, err := localProjectCoordination(t.Context(), linked, engine.SupersessionContext{})
	if err != nil || linkedScope != scope || linkedContext.Commit != commit {
		t.Fatalf("linked worktree coordination: %q %#v %v", linkedScope, linkedContext, err)
	}
	variables := gitContextVariables(t.Context(), gitContextRequest{dir: dir})
	if variables["CI_COMMIT_SHA"] != commit {
		t.Fatalf("Git context commit = %q, want %q", variables["CI_COMMIT_SHA"], commit)
	}
	for _, args := range [][]string{nil, {"--commit", "HEAD"}, {"--staged"}} {
		code, _, output := runChildFixture(t, dir, args...)
		if code != 0 || !strings.Contains(output, "git-compatibility") {
			t.Fatalf("run %v: exit %d, %s", args, code, output)
		}
	}
	code, output, stderr := configInvocation(t, linked, filepath.Join(t.TempDir(), "user.yaml"), nil, "hooks", "install", "pre-commit")
	if code != 0 {
		t.Fatalf("install hook: %d %s %s", code, output, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "pre-commit")); err != nil {
		t.Fatalf("hook not installed in common Git directory: %v", err)
	}
}

func TestGitPathAndRevisionCompatibility(t *testing.T) {
	dir := t.TempDir()
	for _, path := range []string{"relative path ", filepath.Join(dir, "absolute path ")} {
		got, err := gitAbsolutePath(dir, path+"\n")
		want := path
		if !filepath.IsAbs(want) {
			want = filepath.Join(dir, want)
		}
		if err != nil || got != want {
			t.Errorf("Git path %q = %q, %v; want %q", path, got, err, want)
		}
	}
	for _, revision := range []string{"", "--all", "-h", "HEAD\x00"} {
		if err := validateGitRevision(revision); err == nil {
			t.Errorf("accepted unsafe revision %q", revision)
		}
	}
}

func TestLocalRunCoordinationDerivesGitIdentityAndVerifiesOverrides(t *testing.T) {
	dir := localCoordinationDirectory(t)
	t.Setenv("GIT_AUTHOR_NAME", "Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.test")
	t.Setenv("GIT_COMMITTER_NAME", "Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.test")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "state"))
	ctx := context.Background()
	git := func(args ...string) string {
		t.Helper()
		result, err := localContextGit(ctx, dir, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(result)
	}
	git("init", "--quiet", "--initial-branch=main")
	git("commit", "--quiet", "--allow-empty", "-m", "one")
	first := git("rev-parse", "HEAD")
	git("commit", "--quiet", "--allow-empty", "-m", "two")
	second := git("rev-parse", "HEAD")
	app := &application{}
	coordinator, scope, supersession, err := app.localRunCoordination(ctx, dir, engine.SupersessionContext{NewCommit: true})
	if err != nil || coordinator == nil || supersession.Ref != "refs/heads/main" || supersession.Commit != second {
		t.Fatalf("derived context = %#v, %v", supersession, err)
	}
	_, sameScope, previous, err := app.localRunCoordination(ctx, dir, engine.SupersessionContext{Commit: "HEAD~1", Ref: "refs/heads/main", NewCommit: true})
	if err != nil || sameScope != scope || previous.Commit != first {
		t.Fatalf("verified override = %#v scope=%q, %v", previous, sameScope, err)
	}
	_, refOverride, err := localProjectCoordination(ctx, dir, engine.SupersessionContext{Ref: "main"})
	if err != nil || refOverride.Ref != supersession.Ref || refOverride.Commit != supersession.Commit {
		t.Fatalf("canonical ref override = %#v, %v", refOverride, err)
	}
	_, pinned, err := localProjectCoordination(ctx, dir, engine.SupersessionContext{Commit: first})
	if err != nil || pinned.Commit != first || pinned.Ref != "detached:"+first {
		t.Fatalf("pinned non-HEAD commit borrowed current branch: %#v, %v", pinned, err)
	}
	_, pinnedHead, err := localProjectCoordination(ctx, dir, engine.SupersessionContext{Commit: second})
	if err != nil || pinnedHead.Commit != second || pinnedHead.Ref != supersession.Ref {
		t.Fatalf("pinned HEAD context = %#v, %v", pinnedHead, err)
	}
	if _, _, _, err := app.localRunCoordination(ctx, dir, engine.SupersessionContext{Commit: "random-run-id", NewCommit: true}); err == nil {
		t.Fatal("run ID accepted as commit override")
	}
	linked := filepath.Join(dir, "linked")
	git("worktree", "add", "--quiet", "-b", "other", linked, "HEAD")
	_, linkedScope, _, err := app.localRunCoordination(ctx, linked, engine.SupersessionContext{})
	if err != nil || linkedScope != scope {
		t.Fatalf("linked worktree project scope = %q want %q, %v", linkedScope, scope, err)
	}
	mappedScope, mappedContext, err := localProjectCoordination(ctx, linked, engine.SupersessionContext{})
	if err != nil || mappedScope != linkedScope || mappedContext.Commit != second || mappedContext.Ref != "refs/heads/other" {
		t.Fatalf("mapped project context = %q %#v, %v", mappedScope, mappedContext, err)
	}
	mapped := filepath.Join(dir, "mapped")
	if err := os.Mkdir(mapped, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "--quiet", "--initial-branch=main"}, {"commit", "--quiet", "--allow-empty", "-m", "mapped"}} {
		if _, err := localContextGit(ctx, mapped, args...); err != nil {
			t.Fatal(err)
		}
	}
	mappedScope, mappedContext, err = localProjectCoordination(ctx, mapped, engine.SupersessionContext{})
	if err != nil || mappedScope == scope || mappedContext.Ref != "refs/heads/main" || mappedContext.Commit == "" {
		t.Fatalf("independent mapped project context = %q %#v, %v", mappedScope, mappedContext, err)
	}
	_, standaloneScope, standaloneContext, err := app.localRunCoordination(ctx, mapped, engine.SupersessionContext{})
	if err != nil || standaloneScope != mappedScope || standaloneContext != mappedContext {
		t.Fatalf("standalone mapped project context = %q %#v, %v", standaloneScope, standaloneContext, err)
	}
}

func TestLocalRunCoordinationWithoutGitDoesNotInventCommit(t *testing.T) {
	dir := localCoordinationDirectory(t)
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "state"))
	app := &application{}
	coordinator, scope, supersession, err := app.localRunCoordination(context.Background(), dir, engine.SupersessionContext{})
	if err != nil || coordinator == nil || scope == "" || supersession.Commit != "" || supersession.Ref != "" {
		t.Fatalf("non-Git context = %#v, %v", supersession, err)
	}
	for _, optional := range []engine.SupersessionContext{{Ref: "feature"}, {Commit: strings.Repeat("a", 40)}} {
		_, _, result, err := app.localRunCoordination(context.Background(), dir, optional)
		if err != nil || result.Ref != "" || result.Commit != "" || result.NewCommit {
			t.Fatalf("partial optional context = %#v, %v", result, err)
		}
	}
	if _, _, _, err := app.localRunCoordination(context.Background(), dir, engine.SupersessionContext{NewCommit: true}); err == nil {
		t.Fatal("new-commit cancellation invented commit outside Git")
	}

	if _, _, _, err := app.localRunCoordination(context.Background(), dir, engine.SupersessionContext{Ref: "main", Commit: "0123456789abcdef0123456789abcdef", NewCommit: true}); err == nil {
		t.Fatal("random run identity accepted outside Git")
	}
}

func TestNonGitRunRefContextDoesNotRequireCoordinationCommit(t *testing.T) {
	for _, noSupersession := range []bool{false, true} {
		t.Run(fmt.Sprintf("no-supersession=%v", noSupersession), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
			if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(`job:
  rules:
    - if: '$CI_COMMIT_REF_NAME == "feature"'
  script: test "$CI_COMMIT_REF_NAME" = feature
`), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"--ref", "feature"}
			if noSupersession {
				args = append(args, "--no-supersession")
			}
			code, result, output := runChildFixture(t, dir, args...)
			if code != 0 || result.Outcome != engine.OutcomeSuccess {
				t.Fatalf("context-only ref failed: code=%d result=%#v output=%s", code, result, output)
			}
			code, _, output = runChildFixture(t, dir, append(args, "--supersession-ref", "feature")...)
			if code != 2 || !strings.Contains(output, "explicit local coordination requires both") {
				t.Fatalf("explicit partial coordination accepted: code=%d output=%s", code, output)
			}
		})
	}
}
