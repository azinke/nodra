package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/azinke/nodra/pkg/workspace"
)

func TestSnapshotMaterializesPinnedSubmodule(t *testing.T) {
	dir, git, _ := mrRepository(t)
	module, moduleGit, moduleWrite := mrRepository(t)
	moduleWrite("value.txt", "pinned\n")
	moduleGit("add", "value.txt")
	moduleGit("commit", "--quiet", "-m", "pinned")
	nested, nestedGit, nestedWrite := mrRepository(t)
	nestedWrite("nested.txt", "nested pinned\n")
	nestedGit("add", "nested.txt")
	nestedGit("commit", "--quiet", "-m", "nested pinned")
	moduleGit("-c", "protocol.file.allow=always", "submodule", "add", "--quiet", "--", nested, "nested")
	moduleGit("commit", "--quiet", "-m", "nested module")
	git("-c", "protocol.file.allow=always", "submodule", "add", "--quiet", "--", module, "deps/local")
	git("commit", "--quiet", "-m", "pinned module")
	git("-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")
	pinned := git("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "deps", "local", "value.txt"), []byte("working tree\n"), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := newGitSnapshot(t.Context(), dir, pinned, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(snapshot.root)) })
	seeds := newSnapshotSubmoduleSeeds(t.Context(), snapshot, submoduleRemote{})
	t.Cleanup(seeds.Close)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := seeds.seed(canceled, submodulesNormal); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled consumer returned %v", err)
	}
	manager, err := workspace.New(workspace.Options{Root: filepath.Join(t.TempDir(), "scratch"), Source: snapshot.root, Seed: workspace.SeedGit, DeferredSources: true})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := engine.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Finish(t.Context(), runID) })
	for _, test := range []struct {
		name, strategy string
		gitlab         bool
		local, nested  bool
	}{
		{name: "gitlab default", gitlab: true},
		{name: "explicit none", strategy: "none", gitlab: true},
		{name: "normal", strategy: "normal", gitlab: true, local: true},
		{name: "recursive", strategy: "recursive", gitlab: true, local: true, nested: true},
		{name: "neutral default", local: true, nested: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			identity := engine.JobIdentity{RunID: runID, JobID: test.name, Attempt: 1}
			attempt, err := manager.Prepare(t.Context(), identity)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = attempt.Release(t.Context(), false) })
			preparer := snapshotSources{base: manager, seeds: seeds, gitlab: test.gitlab}
			invocation := engine.JobInvocation{Identity: identity, Workspace: attempt.Path(),
				Job: workflow.Job{Action: workflow.Command{Env: map[string]string{"GIT_SUBMODULE_STRATEGY": test.strategy}}}}
			if err := preparer.PrepareSources(t.Context(), invocation, engine.JobOutput{}); err != nil {
				t.Fatal(err)
			}
			checkMaterializedSubmoduleFile(t, attempt.Path(), "deps/local/value.txt", "pinned\n", test.local)
			checkMaterializedSubmoduleFile(t, attempt.Path(), "deps/local/nested/nested.txt", "nested pinned\n", test.nested)
			checkMaterializedSubmoduleFile(t, attempt.Path(), "deps/local/.git/config", "", false)
		})
	}
	entries, err := os.ReadDir(filepath.Dir(snapshot.root))
	if err != nil {
		t.Fatal(err)
	}
	var builds int
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "submodules-") {
			builds++
		}
	}
	if builds != 2 {
		t.Fatalf("expected two shared source variants, found %d", builds)
	}
	got, err := os.ReadFile(filepath.Join(dir, "deps", "local", "value.txt"))
	if err != nil || string(got) != "working tree\n" {
		t.Fatalf("checkout modified source module: %q %v", got, err)
	}
}

func checkMaterializedSubmoduleFile(t *testing.T, root, name, contents string, expected bool) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	if expected && (err != nil || string(got) != contents) || !expected && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file %q: got %q (%v), want present=%v contents %q", name, got, err, expected, contents)
	}
}

func TestSnapshotSubmoduleHTTPSRequiresExplicitTrust(t *testing.T) {
	remote, err := newSubmoduleRemote([]string{"git.example:8443"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := remote.endpoint("https://git.example:8443/team/module.git"); err != nil || got == "" {
		t.Fatalf("allowlisted URL rejected: %q %v", got, err)
	}
	for _, address := range []string{
		"https://git.example/team/module.git", "https://git.example:8443.evil.example/module.git",
		"http://git.example:8443/team/module.git", "../../module.git", "file:///tmp/module.git",
		"https://user:secret@git.example:8443/team/module.git", "https://git.example:8443/team/module.git?token=secret",
		"https://git.example:8443/team/module.git#fragment",
	} {
		if _, err := remote.endpoint(address); err == nil {
			t.Errorf("unsafe URL %q accepted", address)
		}
	}
	for _, host := range []string{"*.example", "git.example/path", "git.example?", "someone@git.example"} {
		if _, err := newSubmoduleRemote([]string{host}, false); err == nil {
			t.Errorf("unsafe host %q accepted", host)
		}
	}
	dir, _, write := mrRepository(t)
	write(".gitmodules", `[submodule "nested name"]
	path = deps/module
	url = https://git.example:8443/team/module.git
`)
	if got, err := frozenSubmoduleURL(t.Context(), dir, "deps/module"); err != nil || got != "https://git.example:8443/team/module.git" {
		t.Fatalf("frozen URL = %q, error %v", got, err)
	}
	remote.offline = true
	if err := remote.fetch(t.Context(), dir, "deps/module", strings.Repeat("1", 40), filepath.Join(t.TempDir(), "target")); err == nil || !strings.Contains(err.Error(), "locally initialized") {
		t.Fatalf("offline error = %v", err)
	}
}

func TestHTTPSSubmoduleGitDoesNotInheritCredentials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX Git command test double")
	}
	bin := t.TempDir()
	git := filepath.Join(bin, "git")
	const script = `#!/bin/sh
set -eu
test -z "${GIT_ASKPASS-}${GIT_CONFIG_COUNT-}${HTTPS_PROXY-}${GIT_SSL_NO_VERIFY-}"
test "$GIT_TERMINAL_PROMPT" = "0"
test "$GIT_CONFIG_NOSYSTEM" = "1"
test -d "$HOME"
test ! -e "$NETRC"
case " $* " in
  *" credential.helper= "*" http.followRedirects=false "*" http.sslVerify=true "*" protocol.https.allow=always "*" --no-recurse-submodules "*" -- https://git.example/team/module.git 1111111111111111111111111111111111111111 ") ;;
  *) exit 88 ;;
esac
`
	if err := os.WriteFile(git, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, key := range []string{"GIT_ASKPASS", "GIT_CONFIG_COUNT", "HTTPS_PROXY", "GIT_SSL_NO_VERIFY"} {
		t.Setenv(key, "ambient-test-value")
	}
	if err := fetchHTTPSSubmodule(t.Context(), t.TempDir(), "https://git.example/team/module.git", strings.Repeat("1", 40)); err != nil {
		t.Fatalf("isolated fetch invocation: %v", err)
	}
}

func TestHTTPSSubmoduleFetchUsesCompatibleGitOptions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX Git command test double")
	}
	bin := t.TempDir()
	const script = `#!/bin/sh
set -eu
case " $* " in
  *" config "*)
    printf 'submodule.test.path\ndeps/module\0submodule.test.url\nhttps://git.example/team/module.git\0'
    ;;
  *" init "*)
    case "$NODRA_TEST_FORMAT" in
      sha1)
        test "$GIT_DEFAULT_HASH" = sha1
        case " $* " in *" --object-format="*) exit 1 ;; esac
        ;;
      sha256)
        case " $* " in *" --object-format=sha256 "*) ;; *) exit 1 ;; esac
        ;;
      *) exit 1 ;;
    esac
    ;;
  *" fetch "*)
    case " $* " in *" --no-write-fetch-head "*) exit 1 ;; esac
    ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_DEFAULT_HASH", "sha256")
	frozen := t.TempDir()
	if err := os.WriteFile(filepath.Join(frozen, ".gitmodules"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	remote, err := newSubmoduleRemote([]string{"git.example"}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		format string
		length int
	}{{"sha1", 40}, {"sha256", 64}} {
		t.Run(test.format, func(t *testing.T) {
			t.Setenv("NODRA_TEST_FORMAT", test.format)
			target := filepath.Join(t.TempDir(), "target")
			if err := remote.fetch(t.Context(), frozen, "deps/module", strings.Repeat("1", test.length), target); err != nil {
				t.Fatalf("fetch %s submodule: %v", test.format, err)
			}
		})
	}
}
