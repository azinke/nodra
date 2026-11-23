package cli

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestCLIInfersPushAndCompareToChanges(t *testing.T) {
	dir, git, write := mrRepository(t)
	git("update-ref", "refs/remotes/origin/feature/x", "main")
	write("committed.txt", "source")
	git("add", "committed.txt")
	git("commit", "--quiet", "-m", "source")
	write("dirty.txt", "local edit")
	write(".gitlab-ci.yml", `
push-change:
  script: echo changed
  rules:
    - changes: [$PUSH_FILE]
compare-change:
  script: echo compared
  rules:
    - changes:
        compare_to: $TARGET_REF
        paths: [$DIRTY_FILE]
unchanged:
  script: echo unchanged
  rules:
    - changes: [base.txt]
`)
	state := t.TempDir()
	code, out, stderr := configInvocation(t, dir, filepath.Join(state, "user.yaml"), nil, "plan", "--storage-root", state, "--format", "json",
		"--env", "PUSH_FILE=committed.txt", "--env", "DIRTY_FILE=dirty.txt", "--env", "TARGET_REF=refs/heads/main")
	if code != 0 || !strings.Contains(out, "push-change") || !strings.Contains(out, "compare-change") || strings.Contains(out, "unchanged") {
		t.Fatalf("local diff exit=%d: %s %s", code, out, stderr)
	}
}

func TestLocalChangesBoundsFailedComparisons(t *testing.T) {
	resolve := localChanges(t.Context(), t.TempDir(), engine.InvocationContext{}, nil, nil, false)
	for index := range maxLocalComparisons {
		if _, err := resolve(fmt.Sprintf("missing/%d", index)); err == nil || !strings.Contains(err.Error(), "local Git history is unavailable") {
			t.Fatalf("comparison %d returned %v", index, err)
		}
	}
	if _, err := resolve("missing/0"); err == nil || !strings.Contains(err.Error(), "local Git history is unavailable") {
		t.Fatalf("cached comparison returned %v", err)
	}
	if _, err := resolve("over-budget"); err == nil || !strings.Contains(err.Error(), "too many distinct") {
		t.Fatalf("over-budget comparison returned %v", err)
	}
}
