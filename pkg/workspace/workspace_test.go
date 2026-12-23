package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func newManager(t *testing.T, options Options) *Manager {
	t.Helper()
	manager, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func prepare(t *testing.T, manager *Manager, runID, jobID string, attempt int) engine.Workspace {
	t.Helper()
	ws, err := manager.Prepare(context.Background(), engine.JobIdentity{RunID: runID, JobID: jobID, Attempt: attempt})
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func listTree(t *testing.T, root string) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(root, func(path string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path != root {
			rel, _ := filepath.Rel(root, path)
			names = append(names, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	return names
}

func TestAttemptWorkspacePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are not supported")
	}
	for _, test := range []struct {
		name     string
		seed     Seed
		deferred bool
	}{
		{name: "copy", seed: SeedCopy},
		{name: "deferred", seed: SeedCopy, deferred: true},
		{name: "empty", seed: SeedEmpty},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := t.TempDir()
			writeFile(t, filepath.Join(source, "file"), "source")
			if err := os.Chmod(filepath.Join(source, "file"), 0644); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(t.TempDir(), "workspaces")
			manager := newManager(t, Options{Root: root, Source: source, Seed: test.seed, DeferredSources: test.deferred})
			ctx := context.Background()
			identity := engine.JobIdentity{RunID: "permissions", JobID: "job", Attempt: 1}
			ws := prepare(t, manager, identity.RunID, identity.JobID, identity.Attempt)
			defer manager.Finish(ctx, identity.RunID)
			defer ws.Release(ctx, false)

			checkMode := func(path string, want os.FileMode) {
				t.Helper()
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Mode().Perm(); got != want {
					t.Fatalf("%s mode = %04o, want %04o", path, got, want)
				}
			}
			checkMode(root, 0700)
			checkMode(filepath.Dir(ws.Path()), 0700)
			checkMode(ws.Path(), 0700)
			if test.deferred {
				if err := manager.PrepareSources(ctx, engine.JobInvocation{Identity: identity, Workspace: ws.Path()}, engine.JobOutput{}); err != nil {
					t.Fatal(err)
				}
				checkMode(ws.Path(), 0700)
			}
			if test.seed != SeedEmpty {
				checkMode(filepath.Join(ws.Path(), "file"), 0644)
			}
			if err := ws.(engine.WorkspaceExecutionPreparer).PrepareExecution(ctx); err != nil {
				t.Fatal(err)
			}
			checkMode(ws.Path(), 0777)
		})
	}
}

func TestConcurrentAttemptsAreIsolated(t *testing.T) {
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "dir", "file.txt"), "original")
	modTime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(source, "dir", "file.txt"), modTime, modTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(source, "dir", "file.txt"), 0750); err != nil {
		t.Fatal(err)
	}
	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "workspaces"), Source: source})

	const attempts = 16
	paths := make([]string, attempts)
	var wg sync.WaitGroup
	errs := make(chan error, attempts)
	for i := range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ws, err := manager.Prepare(context.Background(), engine.JobIdentity{RunID: "run1", JobID: "build/linux", Attempt: i % 2})
			if err != nil {
				errs <- err
				return
			}
			paths[i] = ws.Path()
			errs <- os.WriteFile(filepath.Join(ws.Path(), "dir", "file.txt"), fmt.Append(nil, i), 0644)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	for i, path := range paths {
		if seen[path] {
			t.Fatalf("duplicate workspace %s", path)
		}
		seen[path] = true
		if got := readFile(t, filepath.Join(path, "dir", "file.txt")); got != fmt.Sprint(i) {
			t.Fatalf("workspace %d has %q", i, got)
		}
	}
	if got := readFile(t, filepath.Join(source, "dir", "file.txt")); got != "original" {
		t.Fatalf("source modified: %q", got)
	}

	fresh := prepare(t, manager, "run1", "build", 3)
	info, err := os.Stat(filepath.Join(fresh.Path(), "dir", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(modTime) {
		t.Fatalf("mtime %v, want %v", info.ModTime(), modTime)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0750 {
		t.Fatalf("mode %v, want 0750", info.Mode().Perm())
	}
}

func TestDeferredSourcesMaterializeAfterHooksOnce(t *testing.T) {
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "src", "input"), "snapshot")
	manager := newManager(t, Options{
		Root: filepath.Join(t.TempDir(), "workspaces"), Source: source, DeferredSources: true,
	})
	ctx := context.Background()
	identity := engine.JobIdentity{RunID: "deferred", JobID: "build", Attempt: 1}
	ws := prepare(t, manager, identity.RunID, identity.JobID, identity.Attempt)
	defer manager.Finish(ctx, identity.RunID)
	defer ws.Release(ctx, false)
	if entries := listTree(t, ws.Path()); len(entries) != 0 {
		t.Fatalf("sources were populated before hooks: %v", entries)
	}
	writeFile(t, filepath.Join(ws.Path(), "hook-marker"), "hook")
	writeFile(t, filepath.Join(source, "src", "input"), "later source change")
	invocation := engine.JobInvocation{Identity: identity, Workspace: ws.Path()}
	for range 2 {
		if err := manager.PrepareSources(ctx, invocation, engine.JobOutput{}); err != nil {
			t.Fatal(err)
		}
	}
	if got := readFile(t, filepath.Join(ws.Path(), "src", "input")); got != "snapshot" {
		t.Fatalf("materialization did not preserve the run snapshot: %q", got)
	}
	if got := readFile(t, filepath.Join(ws.Path(), "hook-marker")); got != "hook" {
		t.Fatalf("hook marker changed: %q", got)
	}
	invocation.Workspace = t.TempDir()
	if err := manager.PrepareSources(ctx, invocation, engine.JobOutput{}); err == nil {
		t.Fatal("materialized sources outside the allocated attempt")
	}
}

func TestDeferredSourcesRejectHookPathConflicts(t *testing.T) {
	for _, symlink := range []bool{false, true} {
		t.Run(fmt.Sprintf("symlink=%t", symlink), func(t *testing.T) {
			if symlink && runtime.GOOS == "windows" {
				t.Skip("symlinks require privileges on Windows")
			}
			source := t.TempDir()
			writeFile(t, filepath.Join(source, "src", "input"), "source")
			manager := newManager(t, Options{
				Root: filepath.Join(t.TempDir(), "workspaces"), Source: source, DeferredSources: true,
			})
			ctx := context.Background()
			identity := engine.JobIdentity{RunID: "conflict", JobID: "job", Attempt: 1}
			ws := prepare(t, manager, identity.RunID, identity.JobID, identity.Attempt)
			defer manager.Finish(ctx, identity.RunID)
			defer ws.Release(ctx, false)
			outside := t.TempDir()
			if symlink {
				if err := os.Symlink(outside, filepath.Join(ws.Path(), "src")); err != nil {
					t.Fatal(err)
				}
			} else {
				writeFile(t, filepath.Join(ws.Path(), "src", "hook"), "do not replace")
			}
			err := manager.PrepareSources(ctx, engine.JobInvocation{
				Identity: identity, Workspace: ws.Path(),
			}, engine.JobOutput{})
			if err == nil {
				t.Fatal("source materialization accepted a hook-created conflicting path")
			}
			if entries := listTree(t, outside); len(entries) != 0 {
				t.Fatalf("source materialization escaped the attempt: %v", entries)
			}
		})
	}
}

func TestCopyPreservesSymlinksAndHonorsExclude(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privileges on Windows")
	}
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret"), "secret")
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "keep.txt"), "keep")
	writeFile(t, filepath.Join(source, "excluded", "big"), "big")
	writeFile(t, filepath.Join(source, ".git", "HEAD"), "ref")
	if err := os.Symlink(outside, filepath.Join(source, "link")); err != nil {
		t.Fatal(err)
	}
	// The scratch root nested in the source must not be copied into itself.
	root := filepath.Join(source, ".nodra", "workspaces")
	manager := newManager(t, Options{Root: root, Source: source, Exclude: []string{filepath.Join(source, "excluded")}})

	ws := prepare(t, manager, "run1", "job", 1)
	want := []string{".git", ".git/HEAD", ".nodra", "keep.txt", "link"}
	if got := listTree(t, ws.Path()); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("tree %v, want %v", got, want)
	}
	target, err := os.Readlink(filepath.Join(ws.Path(), "link"))
	if err != nil || target != outside {
		t.Fatalf("link target %q, %v", target, err)
	}
	if err := os.RemoveAll(filepath.Join(ws.Path(), "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "secret")); err != nil {
		t.Fatalf("symlink target touched: %v", err)
	}
}

func TestReleaseAndFinish(t *testing.T) {
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "file"), "data")
	root := filepath.Join(t.TempDir(), "workspaces")
	manager := newManager(t, Options{Root: root, Source: source, KeepOnFailure: true})
	ctx := context.Background()

	passed := prepare(t, manager, "run1", "pass", 1)
	readOnly := filepath.Join(passed.Path(), "ro")
	writeFile(t, filepath.Join(readOnly, "f"), "x")
	if err := os.Chmod(readOnly, 0500); err != nil {
		t.Fatal(err)
	}
	if kept, err := passed.Release(ctx, false); err != nil || kept {
		t.Fatalf("release passed: kept=%v err=%v", kept, err)
	}
	if _, err := os.Stat(passed.Path()); !os.IsNotExist(err) {
		t.Fatalf("passed workspace remains: %v", err)
	}

	failed := prepare(t, manager, "run1", "fail", 1)
	if kept, err := failed.Release(ctx, true); err != nil || !kept {
		t.Fatalf("release failed: kept=%v err=%v", kept, err)
	}
	if kept, err := failed.Release(ctx, false); err != nil || !kept {
		t.Fatalf("release not idempotent: kept=%v err=%v", kept, err)
	}
	if err := manager.Finish(ctx, "run1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(failed.Path()); err != nil {
		t.Fatalf("kept workspace removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "run1", seedName)); !os.IsNotExist(err) {
		t.Fatalf("seed remains: %v", err)
	}

	other := prepare(t, manager, "run2", "job", 1)
	if _, err := other.Release(ctx, false); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := manager.Finish(ctx, "run2"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "run2")); !os.IsNotExist(err) {
		t.Fatalf("run directory remains: %v", err)
	}
}

func TestPrune(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("file leases are tested on Unix")
	}
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "file"), "data")
	root := filepath.Join(t.TempDir(), "workspaces")
	manager := newManager(t, Options{Root: root, Source: source, KeepOnFailure: true})
	ctx := context.Background()

	active := prepare(t, manager, "active", "job", 1)
	expired := prepare(t, manager, "stale", "old", 1)
	retained := prepare(t, manager, "stale", "new", 1)
	prepare(t, manager, "stale", "abandoned", 1)
	for _, ws := range []engine.Workspace{expired, retained} {
		if _, err := ws.Release(ctx, true); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate a crashed process: drop the in-memory run and its lease.
	manager.mu.Lock()
	stale := manager.runs["stale"]
	delete(manager.runs, "stale")
	manager.mu.Unlock()
	stale.lease.Close()
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(expired.Path()+keptSuffix, old, old); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "junk"), "junk")

	result, err := Prune(ctx, root, PruneOptions{Retention: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Runs) != 0 || result.Kept != 1 {
		t.Fatalf("result %+v", result)
	}
	if got, err := os.ReadDir(filepath.Join(root, "stale")); err != nil || len(got) != 3 || got[0].Name() != leaseName {
		t.Fatalf("stale run entries %v, %v", got, err)
	}
	if _, err := os.Stat(retained.Path()); err != nil {
		t.Fatalf("retained workspace removed: %v", err)
	}
	if _, err := os.Stat(active.Path()); err != nil {
		t.Fatalf("active run pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "junk")); err != nil {
		t.Fatalf("junk touched: %v", err)
	}

	result, err = Prune(ctx, root, PruneOptions{Retention: time.Hour, Now: func() time.Time { return time.Now().Add(2 * time.Hour) }})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(result.Runs) != "[stale]" || result.Kept != 0 {
		t.Fatalf("result %+v", result)
	}
	if _, err := os.Stat(active.Path()); err != nil {
		t.Fatalf("active run pruned: %v", err)
	}
}

func TestPruneInterruptedOnlyKeepsInspectableWorkspaces(t *testing.T) {
	root := filepath.Join(t.TempDir(), "scratch")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	options := PruneOptions{InterruptedOnly: true, BeforeRemove: func(_ context.Context, run Run) error {
		if run.ID != "interrupted" || !run.Containers {
			t.Errorf("unexpected cleanup of run %+v", run)
		}
		return nil
	}}
	if result, err := Prune(t.Context(), root, options); err != nil || len(result.Runs) != 0 {
		t.Fatalf("unused root: %+v, %v", result, err)
	}
	writeFile(t, filepath.Join(root, rootMarker), "")
	old := time.Now().Add(-48 * time.Hour)
	for _, run := range []string{"interrupted", "finished"} {
		writeFile(t, filepath.Join(root, run, leaseName), containersMark)
		writeFile(t, filepath.Join(root, run, "failed-a1-x", "output"), "")
		marker := filepath.Join(root, run, "failed-a1-x"+keptSuffix)
		writeFile(t, marker, "")
		if err := os.Chtimes(marker, old, old); err != nil {
			t.Fatal(err)
		}
	}
	unreleased := filepath.Join(root, "interrupted", "job-a1-x")
	writeFile(t, filepath.Join(unreleased, "output"), "")

	for range 2 { // the second pass finds nothing left to clean
		result, err := Prune(t.Context(), root, options)
		if err != nil || len(result.Runs) != 0 {
			t.Fatalf("result %+v, %v", result, err)
		}
		if _, err := os.Stat(unreleased); !os.IsNotExist(err) {
			t.Fatalf("interrupted workspace remains: %v", err)
		}
		for _, run := range []string{"interrupted", "finished"} {
			if _, err := os.Stat(filepath.Join(root, run, "failed-a1-x", "output")); err != nil {
				t.Fatalf("kept workspace of %s run removed: %v", run, err)
			}
		}
		options.BeforeRemove = func(_ context.Context, run Run) error {
			t.Errorf("run %s cleaned again", run.ID)
			return nil
		}
	}
}

func TestSeedGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	source := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", source, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	git("init", "-q")
	writeFile(t, filepath.Join(source, ".gitignore"), "ignored/\n*.log\n")
	writeFile(t, filepath.Join(source, "src", "tracked.go"), "package main")
	git("add", ".")
	git("commit", "-qm", "init")
	writeFile(t, filepath.Join(source, "src", "untracked.go"), "package main")
	writeFile(t, filepath.Join(source, "ignored", "x"), "x")
	writeFile(t, filepath.Join(source, "debug.log"), "x")

	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "ws"), Source: source, Seed: SeedGit})
	ws := prepare(t, manager, "run1", "job", 1)
	want := []string{".gitignore", "src", "src/tracked.go", "src/untracked.go"}
	if got := listTree(t, ws.Path()); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("tree %v, want %v", got, want)
	}

	notRepo := newManager(t, Options{Root: filepath.Join(t.TempDir(), "ws"), Source: t.TempDir(), Seed: SeedGit})
	if _, err := notRepo.Prepare(context.Background(), engine.JobIdentity{RunID: "run1", JobID: "job"}); err == nil {
		t.Fatal("expected git error")
	}
}

func TestSeedEmpty(t *testing.T) {
	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "ws"), Seed: SeedEmpty})
	ws := prepare(t, manager, "run1", "job", 1)
	if got := listTree(t, ws.Path()); len(got) != 0 {
		t.Fatalf("empty workspace contains %v", got)
	}
	if _, err := manager.Prepare(context.Background(), engine.JobIdentity{RunID: "../x", JobID: "job"}); err == nil {
		t.Fatal("expected invalid run ID error")
	}
}

func TestNewHasNoSideEffects(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workspaces")
	manager := newManager(t, Options{Root: root, Source: filepath.Join(t.TempDir(), "missing")})
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("New created the root: %v", err)
	}
	for range 2 {
		if _, err := manager.Prepare(context.Background(), engine.JobIdentity{RunID: "run1", JobID: "job"}); err == nil {
			t.Fatal("expected missing source error")
		}
	}
	for _, options := range []Options{{Root: "relative", Seed: SeedEmpty}, {Root: root, Source: "relative"}, {Root: root, Seed: "bogus"}} {
		if _, err := New(options); err == nil {
			t.Fatalf("New(%+v) accepted invalid options", options)
		}
	}
}

func TestCancelledAttemptDoesNotPoisonRun(t *testing.T) {
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "file"), "data")
	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "ws"), Source: source})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := manager.Prepare(ctx, engine.JobIdentity{RunID: "run1", JobID: "cancelled"}); err == nil {
		t.Fatal("expected cancellation error")
	}
	ws := prepare(t, manager, "run1", "job", 1)
	if got := readFile(t, filepath.Join(ws.Path(), "file")); got != "data" {
		t.Fatalf("workspace has %q", got)
	}
}

func TestPruneOnlyTouchesMarkedRootsAndLeasedRuns(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("file leases are tested on Unix")
	}
	ctx := context.Background()
	unmarked := t.TempDir()
	writeFile(t, filepath.Join(unmarked, "src", "main.go"), "package main")
	if _, err := Prune(ctx, unmarked, PruneOptions{}); err == nil {
		t.Fatal("pruned a directory that is not a workspace root")
	}
	if _, err := os.Stat(filepath.Join(unmarked, "src", "main.go")); err != nil {
		t.Fatalf("unmarked root touched: %v", err)
	}

	root := filepath.Join(t.TempDir(), "workspaces")
	plain := newManager(t, Options{Root: root, Seed: SeedEmpty})
	containers := newManager(t, Options{Root: root, Seed: SeedEmpty, Containers: true})
	for id, manager := range map[string]*Manager{"plain": plain, "boxed": containers} {
		prepare(t, manager, id, "job", 1)
		manager.mu.Lock()
		manager.runs[id].lease.Close()
		delete(manager.runs, id)
		manager.mu.Unlock()
	}
	writeFile(t, filepath.Join(root, "foreign", "keep"), "user data")

	var stopped []Run
	result, err := Prune(ctx, root, PruneOptions{BeforeRemove: func(_ context.Context, run Run) error {
		stopped = append(stopped, run)
		return nil
	}})
	if err != nil || fmt.Sprint(result.Runs) != "[boxed plain]" || fmt.Sprint(stopped) != "[{boxed true []} {plain false []}]" {
		t.Fatalf("prune = %+v, %v, stopped %v", result, err, stopped)
	}
	if _, err := os.Stat(filepath.Join(root, "foreign", "keep")); err != nil {
		t.Fatalf("directory without a lease was pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "foreign", leaseName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prune created a lease in a foreign directory: %v", err)
	}
}

func TestPruneSkipsRunWhenBeforeRemoveFails(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("file leases are tested on Unix")
	}
	root := filepath.Join(t.TempDir(), "workspaces")
	manager := newManager(t, Options{Root: root, Seed: SeedEmpty})
	ws := prepare(t, manager, "stale", "job", 1)
	manager.mu.Lock()
	manager.runs["stale"].lease.Close()
	delete(manager.runs, "stale")
	manager.mu.Unlock()
	result, err := Prune(context.Background(), root, PruneOptions{BeforeRemove: func(context.Context, Run) error {
		return errors.New("container still running")
	}})
	if err == nil || len(result.Runs) != 0 {
		t.Fatalf("prune = %+v, %v", result, err)
	}
	if _, err := os.Stat(ws.Path()); err != nil {
		t.Fatalf("workspace removed despite failed container cleanup: %v", err)
	}
}

func TestPruneUsesRecordedContainerRuntimes(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("file leases are tested on Unix")
	}
	root := filepath.Join(t.TempDir(), "workspaces")
	manager := newManager(t, Options{Root: root, Seed: SeedEmpty})
	ws := prepare(t, manager, "stale", "job", 1)
	recorder, ok := ws.(engine.ContainerRuntimeRecorder)
	if !ok {
		t.Fatal("workspace cannot record container runtimes")
	}
	runtimes := []engine.ContainerRuntime{
		{Path: "/opt/podman", Environment: map[string]string{"HOME": "/home/one"}},
		{Path: "/opt/docker"},
		{Path: "/opt/podman", Environment: map[string]string{"HOME": "/home/two"}},
	}
	for _, entry := range append(runtimes, runtimes[0]) {
		if err := recorder.RecordContainerRuntime(entry); err != nil {
			t.Fatal(err)
		}
	}
	if err := recorder.RecordContainerRuntime(engine.ContainerRuntime{Path: "relative"}); err == nil {
		t.Fatal("accepted relative runtime path")
	}
	manager.mu.Lock()
	manager.runs["stale"].lease.Close()
	delete(manager.runs, "stale")
	manager.mu.Unlock()
	var got Run
	result, err := Prune(context.Background(), root, PruneOptions{BeforeRemove: func(_ context.Context, run Run) error {
		got = run
		return nil
	}})
	if err != nil || len(result.Runs) != 1 || !got.Containers ||
		!reflect.DeepEqual(got.Runtimes, runtimes) {
		t.Fatalf("prune = %#v, %v; recorded run %#v", result, err, got)
	}
}

func TestPruneRejectsInvalidLeaseMarker(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("file leases are tested on Unix")
	}
	root := filepath.Join(t.TempDir(), "workspaces")
	manager := newManager(t, Options{Root: root, Seed: SeedEmpty, Containers: true})
	ws := prepare(t, manager, "stale", "job", 1)
	manager.mu.Lock()
	manager.runs["stale"].lease.Close()
	delete(manager.runs, "stale")
	manager.mu.Unlock()
	if err := os.WriteFile(filepath.Join(root, "stale", leaseName), []byte("unknown\n"), 0600); err != nil {
		t.Fatal(err)
	}

	callbackCalled := false
	result, err := Prune(context.Background(), root, PruneOptions{BeforeRemove: func(context.Context, Run) error {
		callbackCalled = true
		return nil
	}})
	if err == nil || callbackCalled || len(result.Runs) != 0 {
		t.Fatalf("prune = %+v, %v; callback called = %v", result, err, callbackCalled)
	}
	if _, err := os.Stat(ws.Path()); err != nil {
		t.Fatalf("workspace removed with invalid lease marker: %v", err)
	}
}

func TestPruneRequiresCleanupCallbackForContainerRun(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("file leases are tested on Unix")
	}
	root := filepath.Join(t.TempDir(), "workspaces")
	manager := newManager(t, Options{Root: root, Seed: SeedEmpty, Containers: true})
	ws := prepare(t, manager, "stale", "job", 1)
	manager.mu.Lock()
	manager.runs["stale"].lease.Close()
	delete(manager.runs, "stale")
	manager.mu.Unlock()

	result, err := Prune(context.Background(), root, PruneOptions{})
	if err == nil || len(result.Runs) != 0 {
		t.Fatalf("prune = %+v, %v", result, err)
	}
	if _, err := os.Stat(ws.Path()); err != nil {
		t.Fatalf("workspace removed without container cleanup: %v", err)
	}
}

func TestPruneRejectsNilContext(t *testing.T) {
	//lint:ignore SA1012 the test passes a nil context on purpose
	if _, err := Prune(nil, t.TempDir(), PruneOptions{}); err == nil {
		t.Fatal("accepted a nil context")
	}
}

func TestScratchRootSafety(t *testing.T) {
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "file"), "data")
	for name, options := range map[string]Options{
		"source inside root": {Root: filepath.Dir(source), Source: source},
		"root equals source": {Root: source, Source: source},
	} {
		manager := newManager(t, options)
		if _, err := manager.Prepare(context.Background(), engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	occupied := t.TempDir()
	writeFile(t, filepath.Join(occupied, "project.txt"), "user data")
	manager := newManager(t, Options{Root: occupied, Seed: SeedEmpty})
	if _, err := manager.Prepare(context.Background(), engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}); err == nil {
		t.Fatal("adopted a non-empty scratch root")
	}
}

func TestCanceledPrepareStopsWaitingForSeed(t *testing.T) {
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "file"), "data")
	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "workspaces"), Source: source})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := manager.Prepare(ctx, engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}); !errors.Is(err, context.Canceled) {
		// The seed may legitimately win the race; it must then still be usable.
		if err != nil {
			t.Fatalf("prepare = %v", err)
		}
	}
	if err := manager.Finish(context.Background(), "run"); err != nil {
		t.Fatal(err)
	}
}
