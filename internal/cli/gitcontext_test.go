package cli

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestGitContextVariables(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Ada")
	t.Setenv("GIT_AUTHOR_EMAIL", "ada@example.test")
	t.Setenv("GIT_COMMITTER_NAME", "Grace")
	t.Setenv("GIT_COMMITTER_EMAIL", "grace@example.test")
	t.Setenv("GIT_COMMITTER_DATE", "2024-01-02T03:04:05+02:00")
	git := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	git("init", "--quiet", "--initial-branch=feature/x")
	git("commit", "--quiet", "--allow-empty", "-m", "Title line\n\nBody text")
	sha := git("rev-parse", "HEAD")
	git("tag", "-a", "v1", "-m", "Release one")
	ctx := context.Background()
	derive := func(supplied map[string]string, invocation engine.InvocationContext) map[string]string {
		return gitContextVariables(ctx, newGitContextRequest(dir, supplied, invocation))
	}
	expect := func(name string, got map[string]string, want map[string]string, absent ...string) {
		t.Helper()
		for key, value := range want {
			if got[key] != value {
				t.Errorf("%s: %s = %q, want %q", name, key, got[key], value)
			}
		}
		for _, key := range absent {
			if value, exists := got[key]; exists {
				t.Errorf("%s: %s = %q, want unset", name, key, value)
			}
		}
	}

	expect("branch", derive(nil, engine.InvocationContext{}), map[string]string{
		"CI_COMMIT_REF_NAME": "feature/x", "CI_COMMIT_BRANCH": "feature/x", "CI_COMMIT_SHA": sha,
		"CI_COMMIT_SHORT_SHA": sha[:8], "CI_COMMIT_BEFORE_SHA": "0000000000000000000000000000000000000000",
		"CI_COMMIT_TITLE": "Title line", "CI_COMMIT_DESCRIPTION": "\nBody text",
		"CI_COMMIT_MESSAGE": "Title line\n\nBody text\n", "CI_COMMIT_MESSAGE_IS_TRUNCATED": "false",
		"CI_COMMIT_AUTHOR": "Ada <ada@example.test>", "CI_COMMIT_TIMESTAMP": "2024-01-02T03:04:05+02:00",
	}, "CI_COMMIT_TAG")
	expect("supplied tag", derive(map[string]string{"CI_COMMIT_TAG": "v1"}, engine.InvocationContext{}),
		map[string]string{"CI_COMMIT_REF_NAME": "v1", "CI_COMMIT_SHA": sha, "CI_COMMIT_TAG_MESSAGE": "Release one\n"}, "CI_COMMIT_BRANCH")
	expect("merge request", derive(nil, engine.InvocationContext{Event: "merge_request_event"}),
		map[string]string{"CI_COMMIT_REF_NAME": "feature/x", "CI_COMMIT_SHA": sha}, "CI_COMMIT_BRANCH", "CI_COMMIT_TAG")
	expect("explicit branch", derive(map[string]string{"CI_COMMIT_REF_NAME": "feature/x"}, engine.InvocationContext{}),
		map[string]string{"CI_COMMIT_REF_NAME": "feature/x", "CI_COMMIT_BRANCH": "feature/x", "CI_COMMIT_SHA": sha})
	for _, ref := range []string{"missing", "feature/x@{0}", "v1^0"} {
		expect("unresolvable ref "+ref, derive(nil, engine.InvocationContext{Ref: ref}),
			map[string]string{"CI_COMMIT_REF_NAME": ref}, "CI_COMMIT_SHA", "CI_COMMIT_BRANCH", "CI_COMMIT_TAG")
	}
	if got := derive(map[string]string{"CI_COMMIT_REF_NAME": ""}, engine.InvocationContext{}); len(got) != 0 {
		t.Errorf("empty explicit ref produced %#v", got)
	}

	git("commit", "--quiet", "--allow-empty", "-m", "Second")
	expect("supplied sha", derive(map[string]string{"CI_COMMIT_SHA": sha[:12]}, engine.InvocationContext{}),
		map[string]string{"CI_COMMIT_SHORT_SHA": sha[:8], "CI_COMMIT_TITLE": "Title line"}, "CI_COMMIT_REF_NAME", "CI_COMMIT_BRANCH")
	expect("supplied sha with ref", derive(map[string]string{"CI_COMMIT_SHA": sha}, engine.InvocationContext{Ref: "feature/x"}),
		map[string]string{"CI_COMMIT_BRANCH": "feature/x", "CI_COMMIT_SHORT_SHA": sha[:8], "CI_COMMIT_TITLE": "Title line"})
	expect("supplied sha with empty ref", derive(map[string]string{"CI_COMMIT_SHA": sha, "CI_COMMIT_REF_NAME": ""}, engine.InvocationContext{}),
		map[string]string{"CI_COMMIT_TITLE": "Title line"}, "CI_COMMIT_REF_NAME", "CI_COMMIT_BRANCH")
	expect("unknown supplied sha", derive(map[string]string{"CI_COMMIT_SHA": "0123456789abcdef"}, engine.InvocationContext{Ref: "feature/x"}),
		map[string]string{"CI_COMMIT_REF_NAME": "feature/x"}, "CI_COMMIT_SHORT_SHA", "CI_COMMIT_BRANCH", "CI_COMMIT_TITLE")
	t.Setenv("GIT_DIR", t.TempDir())
	expect("inherited GIT_DIR", derive(nil, engine.InvocationContext{}), map[string]string{"CI_COMMIT_BRANCH": "feature/x"})
	os.Unsetenv("GIT_DIR")
	git("reset", "--quiet", "--hard", sha)

	git("config", "column.ui", "always")
	git("checkout", "--quiet", "--detach")
	expect("detached tag", derive(nil, engine.InvocationContext{}),
		map[string]string{"CI_COMMIT_REF_NAME": "v1", "CI_COMMIT_TAG": "v1", "CI_COMMIT_TAG_MESSAGE": "Release one\n"}, "CI_COMMIT_BRANCH")
	git("tag", "v2")
	expect("detached with two tags", derive(nil, engine.InvocationContext{}),
		map[string]string{"CI_COMMIT_SHA": sha}, "CI_COMMIT_REF_NAME", "CI_COMMIT_TAG", "CI_COMMIT_BRANCH")

	git("remote", "add", "origin", "https://example.test/repo.git")
	git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	expect("default branch", derive(nil, engine.InvocationContext{Ref: "missing"}), map[string]string{"CI_DEFAULT_BRANCH": "main"})
	if got := gitContextVariables(ctx, newGitContextRequest(t.TempDir(), nil, engine.InvocationContext{})); len(got) != 0 {
		t.Errorf("non-repository context = %#v", got)
	}
}

func TestGitTimestampFollowsRubyXMLSchema(t *testing.T) {
	for value, want := range map[string]string{
		"1704157445 +0200": "2024-01-02T03:04:05+02:00",
		"1704157445 +0000": "2024-01-02T01:04:05+00:00",
		"1704157445 -0000": "2024-01-02T01:04:05Z",
		"1704157445 +0530": "2024-01-02T06:34:05+05:30",
	} {
		if got, ok := gitTimestamp(value); !ok || got != want {
			t.Errorf("gitTimestamp(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestCommitMessageVariablesFollowGitLab(t *testing.T) {
	long := strings.Repeat("x", 100)
	for _, test := range []struct{ message, title, description string }{
		{"", "No commit message", "No commit message"},
		{"Only title", "Only title", ""},
		{"Title\r\nBody\r\n", "Title", "Body"},
		{long + "\nBody", long, long + "\nBody"},
	} {
		got := commitMessageVariables(test.message)
		if got["CI_COMMIT_TITLE"] != test.title || got["CI_COMMIT_DESCRIPTION"] != test.description {
			t.Errorf("message %q: title=%q description=%q", test.message, got["CI_COMMIT_TITLE"], got["CI_COMMIT_DESCRIPTION"])
		}
	}
	got := commitMessageVariables(strings.Repeat("y", maxCommitMessageBytes+1))
	if got["CI_COMMIT_MESSAGE_IS_TRUNCATED"] != "true" || len(got["CI_COMMIT_MESSAGE"]) != maxCommitMessageBytes {
		t.Errorf("long message was not truncated")
	}
}

func TestNoGitContextDisablesDerivation(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, args := range [][]string{
		{"init", "--quiet", "--initial-branch=topic"},
		{"-c", "user.name=A", "-c", "user.email=a@example.test", "commit", "--quiet", "--allow-empty", "-m", "init"},
	} {
		if output, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, output)
		}
	}
	config := "job:\n  rules:\n    - if: '$CI_COMMIT_BRANCH == \"topic\"'\n  script: echo ok\n"
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	validate := func(env map[string]string, extra ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		args := append([]string{"validate", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json"}, extra...)
		code := Execute(context.Background(), args, Options{
			Dir: dir, UserConfig: filepath.Join(t.TempDir(), "user.yaml"), Stdout: &stdout, Stderr: &stderr,
			LookupEnv: func(name string) (string, bool) { value, ok := env[name]; return value, ok },
		})
		return code, stdout.String() + stderr.String()
	}
	if code, output := validate(nil); code != 0 {
		t.Fatalf("Git-derived branch: code=%d %s", code, output)
	}
	for name, env := range map[string]map[string]string{"flag": nil, "environment": {"NOD_NO_GIT_CONTEXT": "true"}} {
		var extra []string
		if env == nil {
			extra = []string{"--no-git-context"}
		}
		if code, output := validate(env, extra...); code != 2 || !strings.Contains(output, "CI_COMMIT_BRANCH") {
			t.Errorf("%s: Git context was not disabled: code=%d %s", name, code, output)
		}
	}
}
