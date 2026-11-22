package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/frontend/gitlab"
)

func TestMappedWorkspaceDigestBindsFilesAndDirectory(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "source.txt")
	if err := os.WriteFile(path, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	projects := map[string]gitlab.ProjectWorkspace{"a": {Directory: directory}, "b": {Directory: directory}}
	first, err := mappedWorkspaceDigests(context.Background(), projects, "", "", "")
	if err != nil || first["a"] != first["b"] {
		t.Fatalf("shared directory: %v %v", first, err)
	}
	if err := os.WriteFile(path, []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	second, err := mappedWorkspaceDigests(context.Background(), projects, "", "", "")
	if err != nil || first["a"] == second["a"] {
		t.Fatalf("uncommitted files ignored: %v %v", second, err)
	}
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "source.txt"), []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	projects["a"] = gitlab.ProjectWorkspace{Directory: other}
	third, err := mappedWorkspaceDigests(context.Background(), projects, "", "", "")
	if err != nil || second["a"] == third["a"] {
		t.Fatalf("directory identity ignored: %v %v", third, err)
	}
}

func TestRetryRejectsChangedMappedProjectSourceFiles(t *testing.T) {
	project := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(project, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitlab-ci.yml", "build:\n  stage: build\n  script: cat source.txt\ntest:\n  stage: test\n  needs: [build]\n  script: exit 1\n")
	write("source.txt", "first")
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte("bridge:\n  trigger:\n    project: group/other\n    strategy: mirror\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--project-workspace", "group/other=" + project, "--no-git-context"}
	code, first, output := selectionRun(t, dir, state, args...)
	if code != 1 || len(first.Children) != 1 {
		t.Fatalf("mapped project initial code=%d: %s", code, output)
	}
	write("source.txt", "changed without changing CI config or Git commit")
	code, _, output = selectionRun(t, dir, state, append(args, "--retry-from", first.ID)...)
	if code != 2 || !strings.Contains(output, "execution context changed") {
		t.Fatalf("changed mapped source accepted code=%d: %s", code, output)
	}
}
