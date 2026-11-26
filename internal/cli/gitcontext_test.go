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
		"CI_PIPELINE_SOURCE": "push", "CI_COMMIT_REF_NAME": "feature/x", "CI_COMMIT_BRANCH": "feature/x", "CI_COMMIT_SHA": sha,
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
	if got := derive(map[string]string{"CI_COMMIT_REF_NAME": ""}, engine.InvocationContext{}); len(got) != 1 || got["CI_PIPELINE_SOURCE"] != "push" {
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
	projectNames := []string{"CI_PROJECT_PATH", "CI_PROJECT_NAMESPACE", "CI_PROJECT_ROOT_NAMESPACE", "CI_PROJECT_NAME"}
	expect("remote without namespace", derive(nil, engine.InvocationContext{}), nil, projectNames...)
	git("remote", "set-url", "origin", "git@gitlab.example.test:group/sub/project.git")
	expect("origin project", derive(nil, engine.InvocationContext{}), map[string]string{
		"CI_PROJECT_PATH": "group/sub/project", "CI_PROJECT_NAMESPACE": "group/sub",
		"CI_PROJECT_ROOT_NAMESPACE": "group", "CI_PROJECT_NAME": "project",
	})
	expect("supplied project", derive(map[string]string{"CI_PROJECT_PATH": "other/name"}, engine.InvocationContext{}), map[string]string{
		"CI_PROJECT_PATH": "other/name", "CI_PROJECT_NAMESPACE": "other", "CI_PROJECT_ROOT_NAMESPACE": "other", "CI_PROJECT_NAME": "name",
	})
	expect("supplied project without namespace", gitContextVariables(ctx, gitContextRequest{dir: dir, project: "solo", projectKnown: true}), nil, projectNames...)
	if got := gitContextVariables(ctx, newGitContextRequest(t.TempDir(), nil, engine.InvocationContext{})); len(got) != 0 {
		t.Errorf("non-repository context = %#v", got)
	}
}

func TestOriginProjectPath(t *testing.T) {
	for remote, want := range map[string]string{
		"git@gitlab.com:libeigen/eigen.git":             "libeigen/eigen",
		"gitlab.com:group/sub/project\n":                "group/sub/project",
		"https://user:token@example.test/a/b.git/":      "a/b",
		"ssh://git@example.test:2222/group/project.git": "group/project",
		"https://example.test/project.git":              "",
		"file:///srv/git/group/project.git":             "",
		"/srv/git/group/project.git":                    "",
		"./group:x/project":                             "",
		"C:/repos/group/project":                        "",
		"https://example.test/group/../project":         "",
	} {
		if got := originProjectPath(remote); got != want {
			t.Errorf("originProjectPath(%q) = %q, want %q", remote, got, want)
		}
	}
}

func TestGitLabPipelineSourceDefaultsToPush(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	if output, err := exec.Command("git", "-C", dir, "init", "--quiet").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, output)
	}
	config := `include:
  - local: included.yml
    rules:
      - if: '$CI_PIPELINE_SOURCE == "EVENT_VALUE"'
      - if: '$CI_PIPELINE_SOURCE == null'
workflow:
  rules:
    - if: '$CI_PIPELINE_SOURCE == "EVENT_VALUE"'
    - if: '$CI_PIPELINE_SOURCE == null'
`
	included := `job:
  rules:
    - if: '$CI_PIPELINE_SOURCE == "EVENT_VALUE"'
    - if: '$CI_PIPELINE_SOURCE == null'
  script: echo "source=$CI_PIPELINE_SOURCE"
`
	for _, test := range []struct {
		name, source string
		args         []string
		outsideGit   bool
	}{
		{name: "empty repository", source: "push"},
		{name: "event override", source: "schedule", args: []string{"--event", "schedule"}},
		{name: "environment override", source: "web", args: []string{"--event", "schedule", "--env", "CI_PIPELINE_SOURCE=web"}},
		{name: "disabled", source: "schedule", args: []string{"--no-git-context"}},
		{name: "outside Git", source: "schedule", outsideGit: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspace := dir
			if test.outsideGit {
				workspace = t.TempDir()
			}
			for name, content := range map[string]string{".gitlab-ci.yml": config, "included.yml": included} {
				if err := os.WriteFile(filepath.Join(workspace, name), []byte(strings.ReplaceAll(content, "EVENT_VALUE", test.source)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr bytes.Buffer
			args := append([]string{"validate", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json"}, test.args...)
			code := Execute(context.Background(), args, Options{
				Dir: workspace, UserConfig: filepath.Join(t.TempDir(), "user.yaml"), Stdout: &stdout, Stderr: &stderr,
				LookupEnv: func(string) (string, bool) { return "", false },
			})
			output := stdout.String() + stderr.String()
			if code != 0 || !strings.Contains(output, `"jobs":1`) {
				t.Fatalf("source %q: code=%d %s", test.source, code, output)
			}
			if test.name == "empty repository" {
				if output, err := exec.Command("git", "-C", workspace, "-c", "user.name=Test", "-c", "user.email=test@example.test",
					"commit", "--quiet", "--allow-empty", "-m", "initial").CombinedOutput(); err != nil {
					t.Fatalf("git commit: %v %s", err, output)
				}
				stdout.Reset()
				stderr.Reset()
				code = Execute(context.Background(), []string{
					"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--shell", "sh",
					"--storage-root", filepath.Join(workspace, "state"), "--format", "json",
				}, Options{
					Dir: workspace, UserConfig: filepath.Join(t.TempDir(), "user.yaml"), Stdout: &stdout, Stderr: &stderr,
					LookupEnv: func(name string) (string, bool) {
						if name == "PATH" {
							return os.Getenv("PATH"), true
						}
						return "", false
					},
				})
				if code != 0 || !strings.Contains(stderr.String(), "source=push") {
					t.Fatalf("job source: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
				}
			}
		})
	}
}

func TestGitLabWorkflowWithOptionalMergeRequestVariables(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	git := func(args ...string) {
		t.Helper()
		if output, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, output)
		}
	}
	git("init", "--quiet", "--initial-branch=main")
	git("-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "--quiet", "--allow-empty", "-m", "initial")
	git("tag", "v1")
	config := `workflow:
  rules:
    - if: '$CI_PIPELINE_SOURCE == "merge_request_event"'
    - if: '$CI_COMMIT_BRANCH && $CI_OPEN_MERGE_REQUESTS && $CI_PIPELINE_SOURCE == "push"'
      when: never
    - if: '$CI_COMMIT_BRANCH'
    - if: '$CI_COMMIT_TAG'
job:
  rules:
    - when: always
  script: echo ok
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	validate := func(extra ...string) (int, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		args := append([]string{"validate", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json"}, extra...)
		code := Execute(context.Background(), args, Options{
			Dir: dir, UserConfig: filepath.Join(t.TempDir(), "user.yaml"), Stdout: &stdout, Stderr: &stderr,
			LookupEnv: func(string) (string, bool) { return "", false },
		})
		return code, stdout.String() + stderr.String()
	}
	if code, output := validate(); code != 0 || !strings.Contains(output, `"jobs":1`) {
		t.Fatalf("branch without open MR: code=%d %s", code, output)
	}
	if code, output := validate("--env", "CI_OPEN_MERGE_REQUESTS=group/project!1"); code != 2 || !strings.Contains(output, "gitlab.workflow.excluded") {
		t.Fatalf("branch with open MR: code=%d %s", code, output)
	}
	if code, output := validate("--event", "merge_request_event"); code != 0 || !strings.Contains(output, `"jobs":1`) {
		t.Fatalf("merge request event: code=%d %s", code, output)
	}
	git("checkout", "--quiet", "--detach")
	if code, output := validate(); code != 0 || !strings.Contains(output, `"jobs":1`) {
		t.Fatalf("tag pipeline: code=%d %s", code, output)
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
	config := "job:\n  rules:\n    - if: '$CI_COMMIT_BRANCH == \"topic\"'\n  script: echo ok\nfallback:\n  script: echo ok\n"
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
	if code, output := validate(nil); code != 0 || !strings.Contains(output, `"jobs":2`) {
		t.Fatalf("Git-derived branch: code=%d %s", code, output)
	}
	for name, env := range map[string]map[string]string{"flag": nil, "environment": {"NOD_NO_GIT_CONTEXT": "true"}} {
		var extra []string
		if env == nil {
			extra = []string{"--no-git-context"}
		}
		if code, output := validate(env, extra...); code != 0 || !strings.Contains(output, `"jobs":1`) {
			t.Errorf("%s: Git context was not disabled: code=%d %s", name, code, output)
		}
	}
}
