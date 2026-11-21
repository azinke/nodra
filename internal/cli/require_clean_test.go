package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestRequireCleanWorkspace(t *testing.T) {
	for _, kind := range []string{"clean", "staged", "unstaged", "deleted", "untracked", "ignored", "detached", "subdirectory"} {
		t.Run(kind, func(t *testing.T) {
			dir, git, write := mrRepository(t)
			workspace := dir
			wantDirty := false
			switch kind {
			case "staged", "unstaged":
				write("base.txt", "changed")
				if kind == "staged" {
					git("add", "base.txt")
				}
				wantDirty = true
			case "deleted":
				if err := os.Remove(filepath.Join(dir, "deleted.txt")); err != nil {
					t.Fatal(err)
				}
				wantDirty = true
			case "untracked":
				git("config", "status.showUntrackedFiles", "no")
				write("untracked\nname.txt", "new")
				wantDirty = true
			case "ignored":
				write(".gitignore", "ignored.txt\n")
				git("add", ".gitignore")
				git("commit", "--quiet", "-m", "ignore")
				write("ignored.txt", "allowed")
			case "detached":
				git("checkout", "--quiet", "--detach", "HEAD")
			case "subdirectory":
				workspace = filepath.Join(dir, "nested")
				if err := os.Mkdir(workspace, 0700); err != nil {
					t.Fatal(err)
				}
				write("base.txt", "changed outside workspace")
				wantDirty = true
			}
			err := requireCleanWorkspace(context.Background(), workspace)
			if wantDirty {
				if err == nil || !strings.Contains(err.Error(), "has staged, unstaged or untracked") {
					t.Fatalf("dirty checkout accepted or unexpected error: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRequireCleanWorkspaceRequiresCommittedWorkingTree(t *testing.T) {
	dir, git, _ := mrRepository(t)
	git("checkout", "--quiet", "--orphan", "unborn")
	if err := requireCleanWorkspace(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "committed HEAD") {
		t.Fatalf("unborn checkout accepted: %v", err)
	}
	nonGit := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(nonGit))
	if err := requireCleanWorkspace(context.Background(), nonGit); err == nil || !strings.Contains(err.Error(), "Git working tree") {
		t.Fatalf("non-Git workspace accepted: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := requireCleanWorkspace(ctx, dir); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation was lost: %v", err)
	}
}

func TestRequireCleanWorkspaceIncludesSubmoduleChanges(t *testing.T) {
	dir, git, _ := mrRepository(t)
	source, _, _ := mrRepository(t)
	git("-c", "protocol.file.allow=always", "submodule", "add", "--quiet", source, "module")
	git("commit", "--quiet", "-am", "submodule")
	if err := requireCleanWorkspace(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	git("config", "submodule.module.ignore", "all")
	if err := os.WriteFile(filepath.Join(dir, "module", "base.txt"), []byte("dirty submodule"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := requireCleanWorkspace(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "has staged, unstaged or untracked") {
		t.Fatalf("ignored submodule changes bypassed enforcement: %v", err)
	}
}

func TestRunRequireCleanPreflight(t *testing.T) {
	for _, kind := range []string{"gitlab-clean", "json-clean", "dirty-required", "dirty-default"} {
		t.Run(kind, func(t *testing.T) {
			dir, git, write := mrRepository(t)
			write(".gitignore", "store/\nstate/\n")
			write(".gitlab-ci.yml", "job:\n  rules:\n    - when: always\n  script: echo clean-run-executed\n")
			write("workflow.json", testSource(t, "success"))
			git("add", ".")
			git("commit", "--quiet", "-m", "workflow")
			args := []string{"--require-clean"}
			switch kind {
			case "gitlab-clean":
				args = append(args, "--mr", "main")
			case "json-clean":
				args = append(args, "--frontend", "json", "--file", "workflow.json")
			case "dirty-required", "dirty-default":
				write("untracked.txt", "not committed")
				if kind == "dirty-default" {
					args = nil
				}
			}
			code, result, output := runChildFixture(t, dir, args...)
			if kind == "dirty-required" {
				if code != 2 || strings.Contains(output, "clean-run-executed") {
					t.Fatalf("dirty run executed: code=%d output=%s", code, output)
				}
				if _, err := os.Stat(filepath.Join(dir, "store")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("rejected run created storage: %v", err)
				}
			} else if code != 0 || result.Outcome != engine.OutcomeSuccess {
				t.Fatalf("run rejected: code=%d result=%#v output=%s", code, result, output)
			}
		})
	}
}

func TestRunRequireCleanChecksMappedProject(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		name := "clean"
		if dirty {
			name = "dirty"
		}
		t.Run(name, func(t *testing.T) {
			dir, git, write := mrRepository(t)
			project, projectGit, projectWrite := mrRepository(t)
			write(".gitignore", "store/\nstate/\n")
			write(".gitlab-ci.yml", "bridge:\n  trigger:\n    project: team/child\n    strategy: mirror\n")
			git("add", ".")
			git("commit", "--quiet", "-m", "parent")
			projectWrite(".gitlab-ci.yml", "child:\n  script: echo child-run-executed\n")
			projectGit("add", ".")
			projectGit("commit", "--quiet", "-m", "child")
			if dirty {
				projectWrite("untracked.txt", "not committed")
			}
			args := []string{"--project-workspace", "team/child=" + project}
			code, result, output := runChildFixture(t, dir, append(args, "--require-clean")...)
			if dirty {
				if code != 2 || !strings.Contains(output, `project \"team/child\"`) || strings.Contains(output, "child-run-executed") {
					t.Fatalf("dirty project executed: code=%d output=%s", code, output)
				}
				code, result, output = runChildFixture(t, dir, args...)
			}
			if code != 0 || result.Outcome != engine.OutcomeSuccess || len(result.Children) != 1 {
				t.Fatalf("project run rejected: code=%d result=%#v output=%s", code, result, output)
			}
		})
	}
}
