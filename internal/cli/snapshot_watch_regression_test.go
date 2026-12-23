package cli

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/engine"
)

func TestWatchModeRespectsFalseOverrides(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	config := "version: 1\ncommands: {run: {watch-interval: 500ms, shell-on-failure: true}}\n"
	if err := os.WriteFile(user, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"explicit retry", []string{"--retry"}, "--watch cannot be used with --retry"},
		{"saved shell", nil, "--watch cannot be used with --shell-on-failure"},
		{"disabled modes", []string{"--retry=false", "--staged=false", "--shell-on-failure=false"}, "--watch-interval must be at least 100ms"},
		{"explicit changed paths", []string{"--shell-on-failure=false", "--changed-path=a"}, "--watch cannot be used with --changed-path"},
		{"explicit failure-shell wait", []string{"--shell-on-failure=false", "--failure-shell-wait=10s"}, "--watch cannot be used with --failure-shell-wait"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Stop at the next validation so the test never starts a watch loop.
			args := append([]string{"run", "--watch", "--watch-interval=1ms"}, test.flags...)
			code, output, stderr := configInvocation(t, dir, user, nil, args...)
			if code != 2 || !strings.Contains(stderr, test.want) {
				t.Fatalf("watch exit=%d stdout=%s stderr=%s", code, output, stderr)
			}
		})
	}
}

type watchResultWriter struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (output *watchResultWriter) Write(data []byte) (int, error) {
	n, err := output.Buffer.Write(data)
	output.cancel()
	return n, err
}

func TestWatchPreservesSavedFlagSource(t *testing.T) {
	dir, state := t.TempDir(), t.TempDir()
	user := filepath.Join(state, "user.yaml")
	if err := os.WriteFile(user, []byte("version: 1\ncommands: {run: {failure-shell-wait: 10s}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(testSource(t, "success")), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stdout := &watchResultWriter{cancel: cancel}
	var stderr bytes.Buffer
	code := Execute(ctx, []string{"run", "--simulate", "--watch", "--storage-root", state}, Options{
		Dir: dir, UserConfig: user, Stdout: stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code != 130 || !strings.Contains(stdout.String(), ": success") || strings.Contains(stderr.String(), "requires --shell-on-failure") {
		t.Fatalf("watch exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestWatchTuningRequiresWatchWhenExplicit(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	for _, flag := range []string{"--watch-interval=1s", "--watch-content"} {
		code, output, stderr := configInvocation(t, dir, user, nil, "run", "--simulate", flag, "--format=json")
		if code != 2 || !strings.Contains(output, "requires --watch") {
			t.Errorf("run with %s: exit=%d stdout=%s stderr=%s", flag, code, output, stderr)
		}
	}
}

func TestSimulateInGitRepositoryWithCommit(t *testing.T) {
	dir, git, write := mrRepository(t)
	// The GitLab frontend supplies the ref and commit without explicit options.
	write(".gitlab-ci.yml", "build:\n  script: [echo hi]\n")
	git("add", ".gitlab-ci.yml")
	git("commit", "--quiet", "-m", "workflow")
	private := t.TempDir()
	user := filepath.Join(private, "user.yaml")
	for name, flags := range map[string][]string{
		"default":  nil,
		"staged":   {"--staged"},
		"explicit": {"--supersession-ref=main", "--supersession-commit=" + strings.Repeat("a", 40)},
	} {
		t.Run(name, func(t *testing.T) {
			args := append([]string{"run", "--simulate", "--storage-root", filepath.Join(private, name), "--format=json"}, flags...)
			code, output, stderr := configInvocation(t, dir, user, nil, args...)
			if code != 0 || !strings.Contains(output, `"outcome":"success"`) {
				t.Fatalf("simulate exit=%d stdout=%s stderr=%s", code, output, stderr)
			}
		})
	}
}

func TestStagedRunCommandDefaultsRespectDisabledRequireClean(t *testing.T) {
	dir, git, write := mrRepository(t)
	git("checkout", "--quiet", "--orphan", "first-commit")
	write("nod.workflow.json", testSource(t, "success"))
	git("add", "nod.workflow.json")
	private := t.TempDir()
	user := filepath.Join(private, "user.yaml")
	config := "version: 1\ncommands: {run: {require-clean: true}}\n"
	if err := os.WriteFile(user, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"run", "--staged", "--simulate", "--storage-root", filepath.Join(private, "state"), "--format=json"}
	code, output, stderr := configInvocation(t, dir, user, nil, args...)
	if code != 2 || !strings.Contains(output, "incompatible with --ref, --mr and staged --require-clean") {
		t.Fatalf("staged with saved require-clean exit=%d stdout=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, append(args, "--require-clean=false")...)
	if code != 0 || !strings.Contains(output, `"outcome":"success"`) {
		t.Fatalf("staged with disabled require-clean exit=%d stdout=%s stderr=%s", code, output, stderr)
	}
}

func TestWatchSymlinkWorkspaceAndCanonicalStorageExclusions(t *testing.T) {
	for _, gitMode := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "git"}[gitMode], func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "real")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(base, "alias")
			if err := os.Symlink(root, alias); err != nil {
				t.Skip(err)
			}
			if gitMode {
				if _, err := exec.LookPath("git"); err != nil {
					t.Skip("git unavailable")
				}
				if output, err := exec.Command("git", "-C", root, "init", "--quiet").CombinedOutput(); err != nil {
					t.Fatalf("git init: %v %s", err, output)
				}
			}
			file := filepath.Join(root, "source.txt")
			if err := os.WriteFile(file, []byte("one"), 0600); err != nil {
				t.Fatal(err)
			}
			// Test a nonexistent nested exclusion through the opposite alias.
			store := filepath.Join(alias, "private", "storage")
			before, err := watchSnapshot(context.Background(), alias, gitMode, []string{store})
			if err != nil {
				t.Fatal(err)
			}
			if _, exists := before["source.txt"]; !exists {
				t.Fatal("symlink workspace files were not watched")
			}
			if err := os.MkdirAll(filepath.Join(root, "private", "storage"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "private", "storage", "run.json"), []byte("internal"), 0600); err != nil {
				t.Fatal(err)
			}
			afterStore, err := watchSnapshot(context.Background(), root, gitMode, []string{store})
			if err != nil {
				t.Fatal(err)
			}
			if changed := changedWatchPaths(before, afterStore); len(changed) != 0 {
				t.Fatalf("storage writes trigger watch: %v", changed)
			}
			if err := os.WriteFile(file, []byte("changed"), 0600); err != nil {
				t.Fatal(err)
			}
			afterEdit, err := watchSnapshot(context.Background(), alias, gitMode, []string{filepath.Join(root, "private", "storage")})
			if err != nil {
				t.Fatal(err)
			}
			if changed := changedWatchPaths(afterStore, afterEdit); !slices.Equal(changed, []string{"source.txt"}) {
				t.Fatalf("changed paths: %v", changed)
			}
		})
	}
}

func TestSnapshotWorkflowMustResolveInsideFrozenTreeForBothFrontends(t *testing.T) {
	for _, frontend := range []string{"json", "gitlab"} {
		t.Run(frontend, func(t *testing.T) {
			original := t.TempDir()
			frozen := t.TempDir()
			outside := filepath.Join(t.TempDir(), "workflow")
			if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(frozen, "workflow")
			if err := os.Symlink(outside, path); err != nil {
				t.Skip(err)
			}
			s := settings.Settings{Frontend: frontend, Workspace: original, File: filepath.Join(original, "workflow")}
			if _, err := snapshotSettings(s, gitSnapshot{root: frozen}); err == nil {
				t.Fatal("snapshot accepted external workflow symlink")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(frozen, "inside"), []byte("inside"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("inside", path); err != nil {
				t.Fatal(err)
			}
			got, err := snapshotSettings(s, gitSnapshot{root: frozen})
			if err != nil {
				t.Fatal(err)
			}
			if got.Frontend != frontend || got.File != filepath.Join(frozen, "inside") {
				t.Fatalf("effective settings changed unexpectedly: %+v", got)
			}
		})
	}
}

func TestStagedSnapshotPreservesBranchAndFrozenMetadata(t *testing.T) {
	dir, git, _ := mrRepository(t)
	commit := git("rev-parse", "HEAD")
	git("update-ref", "refs/remotes/origin/main", commit)
	git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	snapshot, err := newGitSnapshot(context.Background(), dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(snapshot.root)) })
	variables := snapshot.contextVariables(context.Background(), newGitContextRequest(snapshot.root, nil, engine.InvocationContext{}))
	if variables["CI_COMMIT_BRANCH"] != "feature/x" || variables["CI_COMMIT_REF_NAME"] != "feature/x" || variables["CI_COMMIT_SHA"] != commit || variables["CI_DEFAULT_BRANCH"] != "main" {
		t.Fatalf("staged context: %v", variables)
	}
	committed, err := newGitSnapshot(context.Background(), dir, "HEAD", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(committed.root)) })
	variables = committed.contextVariables(context.Background(), newGitContextRequest(committed.root, nil, engine.InvocationContext{}))
	if variables["CI_COMMIT_BRANCH"] != "" || variables["CI_COMMIT_SHA"] != commit {
		t.Fatalf("commit snapshot must stay detached: %v", variables)
	}
	git("symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	unknownDefault, err := newGitSnapshot(context.Background(), dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(unknownDefault.root)) })
	variables = unknownDefault.contextVariables(context.Background(), newGitContextRequest(unknownDefault.root, nil, engine.InvocationContext{}))
	if _, known := variables["CI_DEFAULT_BRANCH"]; known {
		t.Fatalf("clone invented a default branch: %v", variables)
	}
}

func TestStagedSnapshotBeforeFirstCommitHasBranchWithoutInventingSHA(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "--quiet", "--initial-branch=first-branch"}, {"add", "source"}} {
		if err := os.WriteFile(filepath.Join(dir, "source"), []byte("staged"), 0600); err != nil {
			t.Fatal(err)
		}
		if output, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, output)
		}
	}
	snapshot, err := newGitSnapshot(context.Background(), dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(snapshot.root)) })
	request := newGitContextRequest(snapshot.root, nil, engine.InvocationContext{})
	variables := snapshot.contextVariables(context.Background(), request)
	if variables["CI_COMMIT_BRANCH"] != "first-branch" || variables["CI_COMMIT_REF_NAME"] != "first-branch" || variables["CI_COMMIT_SHA"] != "" {
		t.Fatalf("first commit context: %v", variables)
	}
	request.ref, request.refKnown = "explicit", true
	if variables := snapshot.contextVariables(context.Background(), request); variables["CI_COMMIT_BRANCH"] != "" || variables["CI_COMMIT_REF_NAME"] != "explicit" {
		t.Fatalf("caller context overwritten: %v", variables)
	}
}

func TestSnapshotInvocationSettingsUseWorkingCheckout(t *testing.T) {
	dir, git, write := mrRepository(t)
	write(".nod.yaml", "version: 1\nfrontend: gitlab\nfile: custom-ci.yml\n")
	write("custom-ci.yml", "job: {script: echo staged}\n")
	git("add", ".nod.yaml", "custom-ci.yml")
	git("commit", "--quiet", "-m", "workflow settings")
	write(".nod.yaml", "version: [\n")
	code, output, _ := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, "validate", "--commit", "HEAD", "--format", "json", "--runners=")
	if code != 2 || !strings.Contains(output, "parse configuration") {
		t.Fatalf("invalid working settings did not fail before snapshot: %d %s", code, output)
	}
	if err := os.Remove(filepath.Join(dir, ".nod.yaml")); err != nil {
		t.Fatal(err)
	}
	code, output, _ = configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, "validate", "--commit", "HEAD", "--format", "json", "--runners=")
	if code != 2 || !strings.Contains(output, "nod.workflow.json") {
		t.Fatalf("snapshot settings unexpectedly replaced invocation defaults: %d %s", code, output)
	}
}

func TestSnapshotCanonicalTemporaryRootAndStableSourceRebasing(t *testing.T) {
	dir, git, write := mrRepository(t)
	write(".gitlab-ci.yml", "job: {script: echo frozen}\n")
	write("child.yml", "child: {script: echo child}\n")
	git("add", ".gitlab-ci.yml", "child.yml")
	git("commit", "--quiet", "-m", "workflow")
	tempRoot := t.TempDir()
	real := filepath.Join(tempRoot, "real")
	alias := filepath.Join(tempRoot, "alias")
	if err := os.Mkdir(real, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Skip(err)
	}
	t.Setenv("TMPDIR", alias)
	snapshot, err := newGitSnapshot(context.Background(), dir, "HEAD", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(snapshot.root)) })
	resolved, err := filepath.EvalSymlinks(snapshot.root)
	if err != nil || resolved != snapshot.root {
		t.Fatalf("temporary snapshot root is not canonical: %q %q %v", snapshot.root, resolved, err)
	}
	_, err = snapshotSettings(settings.Settings{Frontend: "gitlab", Workspace: dir, File: filepath.Join(dir, ".gitlab-ci.yml")}, snapshot)
	if err != nil {
		t.Fatalf("contained workflow under TMPDIR alias rejected: %v", err)
	}
	sources := []engine.Source{{Identity: filepath.Join(snapshot.root, ".gitlab-ci.yml"), Digest: "root"}, {Identity: filepath.Join(snapshot.root, "child.yml"), Digest: "child"}, {Identity: "https://trusted.example/config", Digest: "remote"}}
	rebased := snapshot.rebaseSources(sources, dir)
	if rebased[0].Identity != filepath.Join(dir, ".gitlab-ci.yml") || rebased[1].Identity != filepath.Join(dir, "child.yml") || rebased[2].Identity != sources[2].Identity || sources[0].Identity != filepath.Join(snapshot.root, ".gitlab-ci.yml") {
		t.Fatalf("source identities were not stably rebased: %#v", rebased)
	}
}
