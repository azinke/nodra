package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func testGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "protocol.file.allow=always"}, args...)...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
}

func TestContainerGitSeedMixedAttempts(t *testing.T) {
	requireGit(t)
	sub := t.TempDir()
	testGit(t, sub, "init", "-q")
	writeFile(t, filepath.Join(sub, "tracked"), "submodule")
	testGit(t, sub, "add", ".")
	testGit(t, sub, "commit", "-qm", "initial")

	source := t.TempDir()
	testGit(t, source, "init", "-q")
	writeFile(t, filepath.Join(source, ".gitignore"), "ignored\nforced\n")
	writeFile(t, filepath.Join(source, "tracked"), "snapshot")
	writeFile(t, filepath.Join(source, "ignored"), "ignored")
	writeFile(t, filepath.Join(source, "forced"), "tracked despite ignore")
	writeFile(t, filepath.Join(source, "untracked"), "untracked")
	writeFile(t, filepath.Join(source, "excluded"), "excluded")
	testGit(t, source, "add", ".gitignore", "tracked")
	testGit(t, source, "add", "-f", "forced")
	testGit(t, source, "commit", "-qm", "initial")
	testGit(t, source, "submodule", "add", "-q", sub, "module")
	writeFile(t, filepath.Join(source, "module", "extra"), "submodule untracked")
	writeFile(t, filepath.Join(source, "module", ".gitignore"), "ignored-sub\n")
	writeFile(t, filepath.Join(source, "module", "ignored-sub"), "ignored")

	ctx := context.Background()
	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "ws"), Source: source,
		Seed: SeedCopy, DeferredSources: true, ContainerGitSeed: true,
		Exclude: []string{filepath.Join(source, "excluded")}})
	defer manager.Finish(ctx, "mixed")
	const n = 8
	workspaces := make([]engine.Workspace, n)
	for i := range n {
		workspaces[i] = prepare(t, manager, "mixed", fmt.Sprintf("job%d", i), 1)
	}
	writeFile(t, filepath.Join(source, "tracked"), "changed")
	writeFile(t, filepath.Join(source, "new-after-snapshot"), "new")

	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i, ws := range workspaces {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- manager.PrepareSources(ctx, engine.JobInvocation{
				Identity:  engine.JobIdentity{RunID: "mixed", JobID: fmt.Sprintf("job%d", i), Attempt: 1},
				Workspace: ws.Path(), ContainerWorkspace: i%2 == 0,
			}, engine.JobOutput{})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for i, ws := range workspaces {
		defer ws.Release(ctx, false)
		for _, name := range []string{"tracked", "forced", "untracked", ".git/HEAD", "module/.git", "module/tracked", "module/extra"} {
			if _, err := os.Lstat(filepath.Join(ws.Path(), name)); err != nil {
				t.Errorf("attempt %d missing %s: %v", i, name, err)
			}
		}
		if got := readFile(t, filepath.Join(ws.Path(), "tracked")); got != "snapshot" {
			t.Errorf("attempt %d got %q", i, got)
		}
		for _, name := range []string{"excluded", "new-after-snapshot"} {
			if _, err := os.Lstat(filepath.Join(ws.Path(), name)); !os.IsNotExist(err) {
				t.Errorf("attempt %d unexpectedly contains %s: %v", i, name, err)
			}
		}
		for _, name := range []string{"ignored", "module/ignored-sub"} {
			_, err := os.Lstat(filepath.Join(ws.Path(), name))
			if (i%2 == 0 && !os.IsNotExist(err)) || (i%2 != 0 && err != nil) {
				t.Errorf("attempt %d unexpected %s: %v", i, name, err)
			}
		}
		if i%2 == 0 {
			testGit(t, ws.Path(), "status", "--porcelain")
			testGit(t, filepath.Join(ws.Path(), "module"), "status", "--porcelain")
		}
	}
}

type failingDiagnosticWriter struct{ err error }

func (w failingDiagnosticWriter) Write([]byte) (int, error) { return 0, w.err }

func TestContainerGitSeedNonRepository(t *testing.T) {
	requireGit(t)
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "file"), "full copy")
	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "ws"), Source: source,
		DeferredSources: true, ContainerGitSeed: true})
	ctx := context.Background()
	defer manager.Finish(ctx, "nonrepo")
	var diagnostic bytes.Buffer
	for _, test := range []struct {
		job       string
		container bool
		output    engine.JobOutput
		wantErr   error
	}{
		{"container", true, engine.JobOutput{Diagnostics: &diagnostic}, nil},
		{"shell", false, engine.JobOutput{Diagnostics: failingDiagnosticWriter{errors.New("unexpected warning")}}, nil},
		{"writer", true, engine.JobOutput{Diagnostics: failingDiagnosticWriter{err: errDiagnostic}}, errDiagnostic},
	} {
		ws := prepare(t, manager, "nonrepo", test.job, 1)
		defer ws.Release(ctx, false)
		err := manager.PrepareSources(ctx, engine.JobInvocation{
			Identity:  engine.JobIdentity{RunID: "nonrepo", JobID: test.job, Attempt: 1},
			Workspace: ws.Path(), ContainerWorkspace: test.container,
		}, test.output)
		if !errors.Is(err, test.wantErr) {
			t.Fatalf("%s error = %v, want %v", test.job, err, test.wantErr)
		}
		if err == nil && readFile(t, filepath.Join(ws.Path(), "file")) != "full copy" {
			t.Fatal("fallback did not copy file")
		}
	}
	if !strings.Contains(diagnostic.String(), "warning") || !strings.Contains(diagnostic.String(), "not a Git repository") {
		t.Fatalf("missing fallback warning: %q", diagnostic.String())
	}
}

func TestContainerGitSeedWithoutGitExecutable(t *testing.T) {
	source := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	if nonrepo, err := gitNonRepository(context.Background(), source); err != nil || !nonrepo {
		t.Fatalf("non-repository with no Git: nonrepo=%t err=%v", nonrepo, err)
	}
	if err := os.Mkdir(filepath.Join(source, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if nonrepo, err := gitNonRepository(context.Background(), source); nonrepo || !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("repository with no Git: nonrepo=%t err=%v", nonrepo, err)
	}
}

func TestContainerGitSeedAncestorMarker(t *testing.T) {
	for _, git := range []bool{false, true} {
		t.Run(fmt.Sprintf("git=%t", git), func(t *testing.T) {
			if git {
				requireGit(t)
			} else {
				t.Setenv("PATH", t.TempDir())
			}
			parent := t.TempDir()
			t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(parent))
			source := filepath.Join(parent, "nested", "source")
			if err := os.MkdirAll(source, 0o700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(parent, ".git")
			if err := os.Mkdir(marker, 0o700); err != nil {
				t.Fatal(err)
			}
			if nonrepo, err := gitNonRepository(context.Background(), source); err != nil || !nonrepo {
				t.Fatalf("empty ancestor marker: nonrepo=%t err=%v", nonrepo, err)
			}
			writeFile(t, filepath.Join(marker, "config"), "")
			if nonrepo, err := gitNonRepository(context.Background(), source); err == nil || nonrepo {
				t.Fatalf("damaged ancestor repository: nonrepo=%t err=%v", nonrepo, err)
			}
		})
	}
}

var errDiagnostic = errors.New("diagnostic failed")

func TestContainerGitSeedGitFailureOnlyFailsContainer(t *testing.T) {
	requireGit(t)
	source := t.TempDir()
	testGit(t, source, "init", "-q")
	writeFile(t, filepath.Join(source, "file"), "content")
	writeFile(t, filepath.Join(source, ".git", "index"), "broken index")
	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "ws"), Source: source,
		DeferredSources: true, ContainerGitSeed: true})
	ctx := context.Background()
	defer manager.Finish(ctx, "broken")
	for _, container := range []bool{false, true} {
		job := fmt.Sprint(container)
		ws := prepare(t, manager, "broken", job, 1)
		defer ws.Release(ctx, false)
		err := manager.PrepareSources(ctx, engine.JobInvocation{
			Identity:  engine.JobIdentity{RunID: "broken", JobID: job, Attempt: 1},
			Workspace: ws.Path(), ContainerWorkspace: container,
		}, engine.JobOutput{})
		if (err != nil) != container {
			t.Fatalf("container=%v error=%v", container, err)
		}
	}
}

func TestContainerGitSeedOptionValidation(t *testing.T) {
	for _, options := range []Options{
		{Seed: SeedCopy},
		{Seed: SeedGit, DeferredSources: true},
		{Seed: SeedEmpty, DeferredSources: true},
	} {
		options.Root, options.Source, options.ContainerGitSeed = t.TempDir(), t.TempDir(), true
		if _, err := New(options); err == nil {
			t.Fatalf("accepted invalid options: %+v", options)
		}
	}
}

func TestContainerGitSeedDoesNotChangeExplicitModes(t *testing.T) {
	requireGit(t)
	source := t.TempDir()
	testGit(t, source, "init", "-q")
	writeFile(t, filepath.Join(source, ".gitignore"), "ignored\n")
	writeFile(t, filepath.Join(source, "ignored"), "ignored")
	writeFile(t, filepath.Join(source, "included"), "included")
	for _, seed := range []Seed{SeedCopy, SeedGit} {
		t.Run(string(seed), func(t *testing.T) {
			manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "ws"), Source: source,
				Seed: seed, DeferredSources: true})
			ctx := context.Background()
			defer manager.Finish(ctx, "explicit")
			ws := prepare(t, manager, "explicit", "job", 1)
			defer ws.Release(ctx, false)
			err := manager.PrepareSources(ctx, engine.JobInvocation{
				Identity:  engine.JobIdentity{RunID: "explicit", JobID: "job", Attempt: 1},
				Workspace: ws.Path(), ContainerWorkspace: true,
			}, engine.JobOutput{})
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"ignored", ".git"} {
				_, err := os.Lstat(filepath.Join(ws.Path(), name))
				if (seed == SeedGit && !os.IsNotExist(err)) || (seed == SeedCopy && err != nil) {
					t.Errorf("seed %s: unexpected %s: %v", seed, name, err)
				}
			}
		})
	}
}

func TestContainerGitSeedBrokenRepositoryMarker(t *testing.T) {
	requireGit(t)
	source := t.TempDir()
	writeFile(t, filepath.Join(source, ".git", "HEAD"), "broken")
	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "ws"), Source: source,
		DeferredSources: true, ContainerGitSeed: true})
	ctx := context.Background()
	defer manager.Finish(ctx, "broken-marker")
	ws := prepare(t, manager, "broken-marker", "job", 1)
	defer ws.Release(ctx, false)
	var warning bytes.Buffer
	err := manager.PrepareSources(ctx, engine.JobInvocation{
		Identity:  engine.JobIdentity{RunID: "broken-marker", JobID: "job", Attempt: 1},
		Workspace: ws.Path(), ContainerWorkspace: true,
	}, engine.JobOutput{Diagnostics: &warning})
	if err == nil || warning.Len() != 0 {
		t.Fatalf("broken repository: error %v, warning %q", err, warning.String())
	}
}

func TestContainerGitSeedMissingGit(t *testing.T) {
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "file"), "content")
	t.Setenv("PATH", t.TempDir())
	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "ws"), Source: source,
		DeferredSources: true, ContainerGitSeed: true})
	ctx := context.Background()
	defer manager.Finish(ctx, "missing-git")
	ws := prepare(t, manager, "missing-git", "job", 1)
	defer ws.Release(ctx, false)
	var warning bytes.Buffer
	err := manager.PrepareSources(ctx, engine.JobInvocation{
		Identity:  engine.JobIdentity{RunID: "missing-git", JobID: "job", Attempt: 1},
		Workspace: ws.Path(), ContainerWorkspace: true,
	}, engine.JobOutput{Diagnostics: &warning})
	if err != nil || !strings.Contains(warning.String(), "not a Git repository") {
		t.Fatalf("missing git: error %v, warning %q", err, warning.String())
	}
	if got := readFile(t, filepath.Join(ws.Path(), "file")); got != "content" {
		t.Fatalf("missing git fallback content = %q", got)
	}
}

func TestContainerGitSeedIsolatesGitEnvironment(t *testing.T) {
	requireGit(t)
	source := t.TempDir()
	testGit(t, source, "init", "-q")
	writeFile(t, filepath.Join(source, ".gitignore"), "ignored\n")
	writeFile(t, filepath.Join(source, "ignored"), "ignored")
	writeFile(t, filepath.Join(source, "included"), "included")
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("GIT_WORK_TREE", t.TempDir())
	t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "missing"))
	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "ws"), Source: source,
		DeferredSources: true, ContainerGitSeed: true})
	ctx := context.Background()
	defer manager.Finish(ctx, "environment")
	ws := prepare(t, manager, "environment", "job", 1)
	defer ws.Release(ctx, false)
	err := manager.PrepareSources(ctx, engine.JobInvocation{
		Identity:  engine.JobIdentity{RunID: "environment", JobID: "job", Attempt: 1},
		Workspace: ws.Path(), ContainerWorkspace: true,
	}, engine.JobOutput{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws.Path(), "included")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws.Path(), "ignored")); !os.IsNotExist(err) {
		t.Fatalf("ignored file copied: %v", err)
	}
}
