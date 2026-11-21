package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func mrRepository(t *testing.T) (string, func(...string) string, func(string, string)) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Local")
	t.Setenv("GIT_AUTHOR_EMAIL", "local@example.test")
	t.Setenv("GIT_COMMITTER_NAME", "Local")
	t.Setenv("GIT_COMMITTER_EMAIL", "local@example.test")
	git := func(args ...string) string {
		t.Helper()
		data, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, data)
		}
		return strings.TrimSpace(string(data))
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "--quiet", "--initial-branch=main")
	write("base.txt", "base")
	write("deleted.txt", "delete")
	write("renamed.txt", "rename")
	git("add", ".")
	git("commit", "--quiet", "-m", "base")
	git("checkout", "--quiet", "-b", "feature/x")
	return dir, git, write
}

func TestLocalMRContextIncludesCompleteLocalChanges(t *testing.T) {
	dir, git, write := mrRepository(t)
	base := git("rev-parse", "main")
	write("committed.txt", "committed")
	git("add", ".")
	git("commit", "--quiet", "-m", "source")
	source := git("rev-parse", "HEAD")
	git("checkout", "--quiet", "main")
	write("target-only.txt", "target")
	git("add", ".")
	git("commit", "--quiet", "-m", "target")
	git("checkout", "--quiet", "feature/x")
	write("staged.txt", "staged")
	git("add", "staged.txt")
	write("base.txt", "unstaged")
	write("untracked\nfile.txt", "untracked")
	write(".gitignore", "ignored.txt\n")
	write("ignored.txt", "ignored")
	git("mv", "renamed.txt", "new-name.txt")
	git("rm", "--quiet", "deleted.txt")
	variables, invocation, err := localMRContext(context.Background(), newGitContextRequest(dir, nil, engine.InvocationContext{}), "main", engine.InvocationContext{})
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"CI_COMMIT_SHA": source, "CI_COMMIT_REF_NAME": "feature/x",
		"CI_PIPELINE_SOURCE": "merge_request_event", "CI_MERGE_REQUEST_DIFF_BASE_SHA": base,
		"CI_MERGE_REQUEST_SOURCE_BRANCH_NAME": "feature/x", "CI_MERGE_REQUEST_TARGET_BRANCH_NAME": "main",
	} {
		if variables[key] != want {
			t.Errorf("%s=%q, want %q", key, variables[key], want)
		}
	}
	for _, key := range []string{"CI_COMMIT_BRANCH", "CI_COMMIT_TAG", "CI_MERGE_REQUEST_ID", "CI_MERGE_REQUEST_IID", "CI_MERGE_REQUEST_LABELS", "CI_MERGE_REQUEST_PROJECT_URL"} {
		if _, exists := variables[key]; exists {
			t.Errorf("fabricated %s", key)
		}
	}
	want := []string{".gitignore", "base.txt", "committed.txt", "deleted.txt", "new-name.txt", "renamed.txt", "staged.txt", "untracked\nfile.txt"}
	if !reflect.DeepEqual(invocation.ChangedPaths, want) {
		t.Errorf("changed=%q, want %q", invocation.ChangedPaths, want)
	}
	for _, alias := range []string{"main", "refs/heads/main"} {
		if !slices.Contains(invocation.ChangesByRef[alias], "target-only.txt") {
			t.Errorf("target tip change missing from %q diff: %q", alias, invocation.ChangesByRef[alias])
		}
	}
	explicit := engine.InvocationContext{Ref: "feature/x", Event: "push", ChangedPaths: []string{}, ChangesByRef: map[string][]string{"main": {"override.txt"}}}
	_, overridden, err := localMRContext(context.Background(), newGitContextRequest(dir, nil, explicit), "main", explicit)
	if err != nil || len(overridden.ChangedPaths) != 0 || !reflect.DeepEqual(overridden.ChangesByRef["main"], []string{"override.txt"}) || overridden.Event != "push" {
		t.Fatalf("explicit context not preserved: %#v %v", overridden, err)
	}
}

func TestLocalMRRejectsInvalidRefsAndSupportsRemoteBranches(t *testing.T) {
	dir, git, _ := mrRepository(t)
	_, empty, err := localMRContext(context.Background(), newGitContextRequest(dir, nil, engine.InvocationContext{}), "main", engine.InvocationContext{})
	if err != nil || empty.ChangedPaths == nil || len(empty.ChangedPaths) != 0 || empty.ChangesByRef["main"] == nil {
		t.Fatalf("empty MR diff must be explicit: %#v %v", empty, err)
	}
	git("update-ref", "refs/remotes/origin/main", "main")
	ctx := context.Background()
	request := newGitContextRequest(dir, nil, engine.InvocationContext{})
	variables, _, err := localMRContext(ctx, request, "refs/remotes/origin/main", engine.InvocationContext{})
	if err != nil || variables["CI_MERGE_REQUEST_TARGET_BRANCH_NAME"] != "main" {
		t.Fatalf("remote tracking target: %#v %v", variables, err)
	}
	git("tag", "tag-only")
	for _, target := range []string{"", "missing", "main~1", "tag-only", "--help", "refs/remotes/origin/HEAD"} {
		if _, _, err := localMRContext(ctx, request, target, engine.InvocationContext{}); err == nil {
			t.Errorf("target %q should fail", target)
		}
	}
	git("commit", "--quiet", "--allow-empty", "-m", "source")
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	if _, _, err := localMRContext(ctx, request, "main", engine.InvocationContext{}); err == nil {
		t.Error("ambiguous target should fail")
	}
	git("checkout", "--quiet", "--detach")
	if _, _, err := localMRContext(ctx, request, "refs/heads/main", engine.InvocationContext{}); err == nil {
		t.Error("detached implicit source should fail")
	}
	explicit := engine.InvocationContext{Ref: "feature/x"}
	if _, _, err := localMRContext(ctx, newGitContextRequest(dir, nil, explicit), "refs/heads/main", explicit); err != nil {
		t.Fatalf("detached explicit source: %v", err)
	}
	git("checkout", "--quiet", "--orphan", "unrelated")
	git("commit", "--quiet", "--allow-empty", "-m", "unrelated")
	if _, _, err := localMRContext(ctx, request, "refs/heads/main", engine.InvocationContext{}); err == nil {
		t.Error("unrelated histories should fail")
	}
}

func TestGitHistoryCacheReadsSourceCheckout(t *testing.T) {
	dir, git, write := mrRepository(t)
	ctx := context.Background()
	initial, err := localGitFileCommits(ctx, dir, []string{"base.txt", "not-tracked.txt"})
	if err != nil || len(initial) != 1 {
		t.Fatalf("initial history: %q %v", initial, err)
	}
	write("base.txt", "uncommitted")
	write("not-tracked.txt", "untracked")
	unchanged, err := localGitFileCommits(ctx, dir, []string{"base.txt"})
	if err != nil || !reflect.DeepEqual(initial, unchanged) {
		t.Fatalf("working content affected commits: %q %v", unchanged, err)
	}
	git("add", "base.txt")
	git("commit", "--quiet", "-m", "changed history")
	changed, err := localGitFileCommits(ctx, dir, []string{"base.*"})
	if err != nil || len(changed) != 1 || changed[0] == initial[0] {
		t.Fatalf("history did not change: %q %v", changed, err)
	}
	write("base.txt", "base")
	git("add", "base.txt")
	git("commit", "--quiet", "-m", "restore identical content")
	restored, err := localGitFileCommits(ctx, dir, []string{"base.txt"})
	if err != nil || len(restored) != 1 || restored[0] == initial[0] {
		t.Fatalf("identical content must retain newer history: %q %v", restored, err)
	}
	missing, err := localGitFileCommits(ctx, dir, []string{"absent.txt", "not-tracked.txt"})
	if err != nil || len(missing) != 0 {
		t.Fatalf("files without commits: %q %v", missing, err)
	}
	if err := os.Remove(filepath.Join(dir, "base.txt")); err != nil {
		t.Fatal(err)
	}
	deleted, err := localGitFileCommits(ctx, dir, []string{"base.txt"})
	if err != nil || len(deleted) != 0 {
		t.Fatalf("deleted file must be ignored: %q %v", deleted, err)
	}
	if _, err := localGitFileCommits(ctx, t.TempDir(), []string{"base.txt"}); err == nil {
		t.Fatal("missing source history should fail")
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "shallow"), []byte(git("rev-parse", "HEAD")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := localGitFileCommits(ctx, dir, []string{"base.txt"}); err == nil {
		t.Fatal("ambiguous shallow history should fail")
	}
	missing, err = localGitFileCommits(ctx, dir, []string{"absent.txt"})
	if err != nil || len(missing) != 0 {
		t.Fatalf("all-missing shallow fallback: %q %v", missing, err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "shallow"), []byte(changed[0]+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	known, err := localGitFileCommits(ctx, dir, []string{"base.txt"})
	if err != nil || !reflect.DeepEqual(known, restored) {
		t.Fatalf("history above shallow boundary is known: %q %v", known, err)
	}
}

func TestCLIMRSimulationAndOverrides(t *testing.T) {
	dir, _, write := mrRepository(t)
	write("untracked.txt", "changed")
	write(".gitlab-ci.yml", `workflow:
  rules:
    - if: '$CI_PIPELINE_SOURCE == "merge_request_event" && $CI_MERGE_REQUEST_TARGET_BRANCH_NAME == "explicit"'
job:
  script: echo ok
  rules:
    - changes: [untracked.txt]
`)
	execute := func(extra ...string) (int, string) {
		var stdout bytes.Buffer
		args := append([]string{"validate", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json"}, extra...)
		code := Execute(context.Background(), args, Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, LookupEnv: func(string) (string, bool) { return "", false }})
		return code, stdout.String()
	}

	code, output := execute("--mr", "main", "--env", "CI_MERGE_REQUEST_TARGET_BRANCH_NAME=explicit")
	if code != 0 || !strings.Contains(output, `"jobs":1`) {
		t.Fatalf("MR validation: %d %s", code, output)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(output), &document); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--mr", "missing"}, {"--mr="}, {"--mr", "main", "--no-git-context"}} {
		if code, output := execute(args...); code != 2 {
			t.Errorf("invalid MR %v: %d %s", args, code, output)
		}
	}

}

func TestLocalGitContextBoundsAndNULPaths(t *testing.T) {
	var output boundedGitOutput
	_, err := io.Copy(&output, strings.NewReader(strings.Repeat("x", maxGitContextBytes+1)))
	if err == nil || output.buffer.Len() > maxGitContextBytes {
		t.Fatal("Git output limit was bypassed")
	}
	if _, err := appendGitPaths(nil, "incomplete.txt"); err == nil {
		t.Fatal("unterminated Git path must fail")
	}
	paths, err := appendGitPaths([]string{"same.txt"}, "name\nwith-newline.txt\x00same.txt\x00")
	if err != nil || !reflect.DeepEqual(paths, []string{"name\nwith-newline.txt", "same.txt"}) {
		t.Fatalf("NUL paths: %q %v", paths, err)
	}
}
