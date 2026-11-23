package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkflowDiscoveryFromWorkingTreeAndSnapshot(t *testing.T) {
	dir, git, write := mrRepository(t)
	write(".gitlab-ci.yaml", "check:\n  script: echo ready\n")
	git("add", ".gitlab-ci.yaml")
	git("commit", "-qm", "workflow")
	commit := git("rev-parse", "HEAD")
	state := t.TempDir()
	validate := func(args ...string) string {
		t.Helper()
		code, output, stderr := configInvocation(t, dir, filepath.Join(state, "user.yaml"), nil,
			append([]string{"validate", "--storage-root", state, "--format", "json"}, args...)...)
		if code != 0 {
			t.Fatalf("validate %v exit=%d: %s %s", args, code, output, stderr)
		}
		return output
	}
	if got := validate(); !strings.Contains(got, ".gitlab-ci.yaml") {
		t.Fatalf("wrong discovered source: %s", got)
	}
	git("rm", "--quiet", ".gitlab-ci.yaml")
	if got := validate("--commit", commit); !strings.Contains(got, ".gitlab-ci.yaml") {
		t.Fatalf("wrong frozen source: %s", got)
	}
}

func TestGenerateShellCompletion(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	code, output, stderr := configInvocation(t, dir, user, nil, "completion", "bash")
	if code != 0 || !strings.Contains(output, "__start_nod") || stderr != "" {
		t.Fatalf("completion exit=%d: %s %s", code, output, stderr)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "completion", "zsh", "--format", "json")
	if code != 0 || !strings.Contains(output, "#compdef nod") || stderr != "" {
		t.Fatalf("JSON completion exit=%d: %s %s", code, output, stderr)
	}
}
