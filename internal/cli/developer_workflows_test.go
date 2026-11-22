package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRunCommitAndStagedUseFrozenFiles(t *testing.T) {
	dir, git, write := mrRepository(t)
	write(".gitlab-ci.yml", "inspect:\n  script: cat base.txt\n")
	write("base.txt", "committed-version\n")
	git("add", ".gitlab-ci.yml", "base.txt")
	git("commit", "--quiet", "-m", "workflow")
	write("base.txt", "staged-version\n")
	git("add", "base.txt")
	write("base.txt", "dirty-version\n")
	for _, item := range []struct {
		name string
		args []string
		want string
	}{
		{"commit", []string{"--commit", "HEAD"}, "committed-version"},
		{"stage", []string{"--staged"}, "staged-version"},
	} {
		t.Run(item.name, func(t *testing.T) {
			code, _, output := runChildFixture(t, dir, item.args...)
			if code != 0 || !strings.Contains(output, item.want) || strings.Contains(output, "dirty-version") {
				t.Fatalf("run = %d, %s", code, output)
			}
		})
	}
	content, err := os.ReadFile(filepath.Join(dir, "base.txt"))
	if err != nil || string(content) != "dirty-version\n" {
		t.Fatalf("working tree changed: %q %v", content, err)
	}
}

func TestWatchSnapshotChangedFiles(t *testing.T) {
	dir, git, write := mrRepository(t)
	write(".gitignore", "ignored\n")
	write("ignored", "one")
	write("delete-me", "one")
	write("update-me", "one")
	git("add", ".gitignore", "delete-me", "update-me")
	ctx := context.Background()
	before, err := watchSnapshot(ctx, dir, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	write("ignored", "two")
	write("new-file", "new")
	write("update-me", "updated")
	if err := os.Remove(filepath.Join(dir, "delete-me")); err != nil {
		t.Fatal(err)
	}
	after, err := watchSnapshot(ctx, dir, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if changed := changedWatchPaths(before, after); !slices.Equal(changed, []string{"delete-me", "new-file", "update-me"}) {
		t.Fatalf("changed files = %v", changed)
	}
}

func TestRunHistoryDiffAndTrends(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	path := filepath.Join(dir, "nod.workflow.json")
	if err := os.WriteFile(path, []byte(testSource(t, "success")), 0600); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for range 2 {
		code, output, stderr := retryInvocation(t, dir, state, "run", "--format", "json")
		if code != 0 {
			t.Fatalf("run failed: %d %s %s", code, output, stderr)
		}
		data := document(t, output, code)["data"].(map[string]any)
		ids = append(ids, data["id"].(string))
	}
	code, output, stderr := retryInvocation(t, dir, state, "runs", "diff", ids[0], ids[1], "--format", "json")
	if code != 0 {
		t.Fatalf("diff failed: %d %s %s", code, output, stderr)
	}
	diff := document(t, output, code)["data"].(map[string]any)
	if diff["same_context"] != true || len(diff["jobs"].([]any)) != 1 {
		t.Fatalf("diff = %v", diff)
	}
	code, output, stderr = retryInvocation(t, dir, state, "runs", "trends", ids[0], "--format", "json")
	if code != 0 {
		t.Fatalf("trends failed: %d %s %s", code, output, stderr)
	}
	trend := document(t, output, code)["data"].(map[string]any)
	if trend["runs"] != float64(2) || len(trend["jobs"].([]any)) != 1 {
		t.Fatalf("trend = %v", trend)
	}
}

func TestStagedRunFromUnbornBranch(t *testing.T) {
	dir, git, write := mrRepository(t)
	git("checkout", "--quiet", "--orphan", "first-commit")
	write(".gitlab-ci.yml", "test:\n  script: printf staged-before-first-commit\n")
	git("add", ".gitlab-ci.yml")
	code, _, output := runChildFixture(t, dir, "--staged")
	if code != 0 || !strings.Contains(output, "staged-before-first-commit") {
		t.Fatalf("initial staged run = %d, %s", code, output)
	}
}

func TestCommitUsesTrustedRunnerFileFromInvocationWorkspace(t *testing.T) {
	dir, git, write := mrRepository(t)
	write(".gitlab-ci.yml", "job: {script: 'echo ok'}\n")
	write("runners.yaml", "historical configuration must not load")
	git("add", ".gitlab-ci.yml", "runners.yaml")
	git("commit", "--quiet", "-m", "workflow with historical runner settings")
	write("runners.yaml", "runners:\n  shell: {executor: shell, run_untagged: true, concurrency: 1}\n")
	code, stdout, stderr := retryInvocation(t, t.TempDir(), t.TempDir(),
		"plan", "--workspace", dir, "--frontend", "gitlab", "--file", filepath.Join(dir, ".gitlab-ci.yml"),
		"--commit", "HEAD", "--runners", "runners.yaml", "--format", "json")
	if code != 0 {
		t.Fatalf("snapshot selected historical runner settings: %d %s %s", code, stdout, stderr)
	}
	plan := document(t, stdout, code)["data"].(map[string]any)
	job := plan["jobs"].([]any)[0].(map[string]any)
	if job["runner"] != "shell" {
		t.Fatalf("plan did not use trusted runner profile: %v", job)
	}
}

func TestCommitRequireCleanChecksInvocationWorkspace(t *testing.T) {
	dir, git, write := mrRepository(t)
	write(".gitlab-ci.yml", "job: {script: 'echo okay'}\n")
	git("add", ".gitlab-ci.yml")
	git("commit", "--quiet", "-m", "workflow")
	write("base.txt", "dirty checkout")
	code, _, output := runChildFixture(t, dir, "--require-clean", "--commit", "HEAD")
	if code != 2 || !strings.Contains(output, "has staged, unstaged or untracked") {
		t.Fatalf("expected dirty original checkout to be rejected: %d %s", code, output)
	}
}
