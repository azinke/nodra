package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMissingSplitIndexBaseUsesFilename(t *testing.T) {
	sha1 := "sharedindex." + strings.Repeat("a", 40)
	sha256 := "sharedindex." + strings.Repeat("b", 64)
	const failure = ": index file open failed: No such file or directory"
	for _, fixture := range []struct {
		diagnostic string
		base       string
	}{
		{"fatal: /tmp/name: index file open failed/copy/" + sha1 + failure, sha1},
		{`fatal: C:\temp\` + sha256 + failure, sha256},
		{"fatal: /tmp/sharedindex." + strings.Repeat("z", 40) + failure, ""},
		{"fatal: /tmp/index" + failure, ""},
	} {
		if got := missingSplitIndexBase(fixture.diagnostic); got != fixture.base {
			t.Errorf("split index base for %q: got %q, want %q", fixture.diagnostic, got, fixture.base)
		}
	}
}

func TestStagedSnapshotPreservesSourceGitState(t *testing.T) {
	for _, kind := range []string{"ordinary", "split", "inherited ordinary", "inherited split"} {
		t.Run(kind, func(t *testing.T) {
			dir, git, write := mrRepository(t)
			write("base.txt", "staged")
			git("add", "base.txt")
			write("base.txt", "unstaged")
			index := filepath.Join(dir, ".git", "index")
			var sharedIndex string
			var sharedMtime time.Time
			if strings.HasSuffix(kind, "split") {
				git("update-index", "--split-index")
				sharedIndex = git("rev-parse", "--path-format=absolute", "--shared-index-path")
				if sharedIndex == "" {
					t.Fatal("Git did not create a split index base")
				}
			}
			if strings.HasPrefix(kind, "inherited ") {
				altDir := t.TempDir()
				altIndex := filepath.Join(altDir, "git-index")
				if err := copySnapshotIndexFile(index, altIndex); err != nil {
					t.Fatal(err)
				}
				index = altIndex
				if sharedIndex != "" {
					// Test Git's fallback to a base alongside an explicit index.
					altBase := filepath.Join(altDir, filepath.Base(sharedIndex))
					if err := copySnapshotIndexFile(sharedIndex, altBase); err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(sharedIndex); err != nil {
						t.Fatal(err)
					}
					sharedIndex = altBase
				}
				t.Setenv("GIT_INDEX_FILE", index)
				if runtime.GOOS != "windows" {
					// Reading a named index and base requires search permission only.
					if err := os.Chmod(altDir, 0300); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(altDir, 0700) })
				}
			}
			if sharedIndex != "" {
				sharedMtime = time.Unix(1_700_000_000, 0)
				if err := os.Chtimes(sharedIndex, sharedMtime, sharedMtime); err != nil {
					t.Fatal(err)
				}
			}
			// Stale split-index bases need no access even when an index is split.
			stale := filepath.Join(dir, ".git", "sharedindex."+strings.Repeat("f", 40))
			if err := os.WriteFile(stale, []byte("unused"), 0000); err != nil {
				t.Fatal(err)
			}

			before, err := os.ReadFile(index)
			if err != nil {
				t.Fatal(err)
			}
			objects := git("cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
			snapshot, err := newGitSnapshot(t.Context(), dir, "", true)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(filepath.Dir(snapshot.root)) })
			if !slices.Equal(snapshot.changed, []string{"base.txt"}) {
				t.Fatalf("changed paths: %v", snapshot.changed)
			}
			content, err := os.ReadFile(filepath.Join(snapshot.root, "base.txt"))
			if err != nil || string(content) != "staged" {
				t.Fatalf("snapshot content: %q, %v", content, err)
			}
			after, err := os.ReadFile(index)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("source index changed: %v", err)
			}
			if got := git("cat-file", "--batch-all-objects", "--batch-check=%(objectname)"); got != objects {
				t.Fatal("snapshot wrote objects to the source repository")
			}
			if sharedIndex != "" {
				info, err := os.Stat(sharedIndex)
				if err != nil || !info.ModTime().Equal(sharedMtime) {
					t.Fatalf("source split index base was refreshed: %v, %v", info, err)
				}
			}
		})
	}
}

func TestInstalledPreCommitUsesIndexBeingCommitted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test launches a POSIX hook and CLI shim")
	}
	dir, git, write := mrRepository(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("NODRA_PRE_COMMIT_TEST_BINARY", executable)
	shim := t.TempDir()
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := "#!/bin/sh\nexec \"$NODRA_PRE_COMMIT_TEST_BINARY\" -test.run '^TestPreCommitCLIHelper$' -- \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "nod"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	const workflowFile = ".gitlab-ci.yml"
	write(".nod.yaml", "version: 1\nfrontend: gitlab\nfile: .gitlab-ci.yml\n")
	const matching = "check: {script: echo check}\n"
	const different = "other: {script: echo other}\n"
	write(workflowFile, matching)
	git("add", workflowFile, ".nod.yaml")
	git("commit", "--quiet", "-m", "add workflow")
	head := git("rev-parse", "HEAD")
	code, _, errText := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, "hooks", "install", "pre-commit", "check")
	if code != 0 {
		t.Fatalf("install pre-commit hook: %d, %s", code, errText)
	}

	assertRejected := func(args ...string) {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-C", dir, "commit", "-m", "candidate"}, args...)...).CombinedOutput()
		if err == nil || !strings.Contains(string(output), `selected job "check" does not exist`) {
			t.Fatalf("hook did not use candidate workflow: %v, %s", err, output)
		}
		if got := git("rev-parse", "HEAD"); got != head {
			t.Fatalf("rejected commit changed HEAD to %s", got)
		}
	}

	write(workflowFile, different)
	git("add", workflowFile)
	write(workflowFile, matching)
	assertRejected()

	write(workflowFile, matching)
	git("add", workflowFile)
	write(workflowFile, different)
	assertRejected("--only", "--", workflowFile)
	if got := git("show", ":"+workflowFile); got != strings.TrimSpace(matching) {
		t.Fatalf("partial commit changed original index: %q", got)
	}

	write(workflowFile, "check: {script: exit 11}\n")
	git("add", workflowFile)
	write("user.yaml", fmt.Sprintf("version: 1\nstorage: {root: %q}\ncommands: {run: {simulate: true, watch: true}}\n", t.TempDir()))
	hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
	installed, err := os.ReadFile(hook)
	if err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []bool{false, true} {
		if legacy {
			script := strings.Replace(string(installed), " --"+skipCommandDefaultsFlag, "", 1)
			if err := os.WriteFile(hook, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
		}
		output, err := exec.Command("git", "-C", dir, "commit", "-m", "candidate").CombinedOutput()
		if err == nil || !strings.Contains(string(output), "exit 11") {
			t.Fatalf("hook (legacy=%t) did not execute the failing job: %v, %s", legacy, err, output)
		}
		if got := git("rev-parse", "HEAD"); got != head {
			t.Fatalf("rejected commit changed HEAD to %s", got)
		}
	}
}

func TestPreCommitCLIHelper(t *testing.T) {
	if os.Getenv("NODRA_PRE_COMMIT_TEST_BINARY") == "" {
		return
	}
	separator := slices.Index(os.Args, "--")
	if separator < 0 {
		return
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	os.Exit(Execute(context.Background(), os.Args[separator+1:], Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: os.Stdout, Stderr: os.Stderr,
		LookupEnv: func(name string) (string, bool) {
			if name == "PATH" {
				return os.LookupEnv(name)
			}
			return "", false
		},
	}))
}
