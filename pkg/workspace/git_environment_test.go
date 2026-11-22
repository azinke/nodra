package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestGitSeedIgnoresInheritedHookRepositoryAndIndex(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	source := t.TempDir()
	for _, args := range [][]string{{"init", "--quiet"}, {"add", "tracked.txt"}} {
		writeFile(t, filepath.Join(source, "tracked.txt"), "tracked")
		cmd := exec.Command("git", append([]string{"-C", source}, args...)...)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, output)
		}
	}
	// An inherited hook index might be locked, absent, or contain a completely
	// different file set. Source seeding must inspect only the selected checkout.
	t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "missing-index"))
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "missing-repository"))
	t.Setenv("GIT_WORK_TREE", t.TempDir())
	include, err := gitFiles(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	if !include("tracked.txt", false) {
		t.Fatal("selected checkout tracked file excluded by inherited hook environment")
	}
	if _, err := os.Stat(os.Getenv("GIT_INDEX_FILE")); !os.IsNotExist(err) {
		t.Fatal("inherited index was created")
	}
}
