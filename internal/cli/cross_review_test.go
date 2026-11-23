package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestStagedSnapshotUsesInheritedTemporaryIndex(t *testing.T) {
	for _, relative := range []bool{false, true} {
		t.Run(map[bool]string{false: "absolute", true: "relative"}[relative], func(t *testing.T) {
			dir, git, write := mrRepository(t)
			index := filepath.Join(dir, ".git", "hook-index")
			data, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(index, data, 0600); err != nil {
				t.Fatal(err)
			}
			t.Chdir(dir)
			if relative {
				index = filepath.Join(".git", "hook-index")
			}
			t.Setenv("GIT_INDEX_FILE", index)
			write("base.txt", "hook-only staged content")
			git("add", "base.txt")
			write("base.txt", "unstaged content")
			before, err := os.ReadFile(index)
			if err != nil {
				t.Fatal(err)
			}
			objects := git("cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
			snapshot, err := newGitSnapshot(context.Background(), dir, "", true)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(filepath.Dir(snapshot.root)) })
			content, err := os.ReadFile(filepath.Join(snapshot.root, "base.txt"))
			if err != nil || string(content) != "hook-only staged content" {
				t.Fatalf("snapshot=%q err=%v", content, err)
			}
			after, err := os.ReadFile(index)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("hook index changed: %v", err)
			}
			if got := git("cat-file", "--batch-all-objects", "--batch-check=%(objectname)"); got != objects {
				t.Fatal("snapshot wrote objects to the source repository")
			}
			t.Setenv("GIT_INDEX_FILE", filepath.Join(dir, ".git", "index"))
			if mainIndex := git("show", ":base.txt"); mainIndex != "base" {
				t.Fatalf("original index changed: %q", mainIndex)
			}
		})
	}
}

func TestWatchSnapshotDetectsSameSizeContentWithRestoredTimestamp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "source.txt")
	if err := os.WriteFile(path, []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	before, err := watchSnapshot(context.Background(), dir, false, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("after!"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := watchSnapshot(context.Background(), dir, false, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if changed := changedWatchPaths(before, after); len(changed) != 1 || changed[0] != "source.txt" {
		t.Fatalf("missed content change: %v", changed)
	}
}

func TestWatchSnapshotDetectsReplacementWithoutReadingContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "source.txt")
	if err := os.WriteFile(path, []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	before, err := watchSnapshot(context.Background(), dir, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(t.TempDir(), "replacement")
	if err := os.WriteFile(replacement, []byte("after!"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	after, err := watchSnapshot(context.Background(), dir, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if changed := changedWatchPaths(before, after); len(changed) != 1 || changed[0] != "source.txt" {
		t.Fatalf("missed replacement: %v", changed)
	}
	if before["source.txt"].digest != [32]byte{} {
		t.Fatal("default watch hashed contents")
	}
}
