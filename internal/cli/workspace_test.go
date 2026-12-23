package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/filelock"
	"github.com/azinke/nodra/pkg/backend/oci"
	"github.com/azinke/nodra/pkg/engine"
	gitlabfrontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/azinke/nodra/pkg/workspace"
)

func TestContainerPruningMarkerIncludesStepsAndChildren(t *testing.T) {
	for _, test := range []struct {
		name, root, child string
		want              bool
	}{
		{"shell", "job: {script: echo safe}", "", false},
		{"image", "job: {image: alpine, script: echo safe}", "", true},
		{"steps", "job:\n  image: alpine\n  run: [{name: one, script: echo safe}]", "", true},
		{"child", "job: {trigger: {include: child.yml, strategy: mirror}}", "job: {image: alpine, script: echo safe}", true},
		{"child shell", "job: {trigger: {include: child.yml, strategy: mirror}}", "job: {script: echo safe}", false},
		{"dynamic child", "generate: {script: echo safe, artifacts: {paths: [child.yml]}}\nbridge: {needs: [generate], trigger: {include: [{artifact: child.yml, job: generate}], strategy: mirror}}", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range map[string]string{".gitlab-ci.yml": test.root, "child.yml": test.child} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			loaded, err := (gitlabfrontend.Frontend{}).Load(context.Background(), engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: dir})
			if err != nil || len(loaded.Diagnostics) != 0 {
				t.Fatalf("load: %v, diagnostics=%v", err, loaded.Diagnostics)
			}
			if got := workflowUsesContainers(loaded.Workflow); got != test.want {
				t.Fatalf("container marker = %v, want %v", got, test.want)
			}
		})
	}
}

func TestDeferredChildWorkspacePruning(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires POSIX shell and file leases")
	}
	for _, containers := range []bool{false, true} {
		t.Run(fmt.Sprintf("containers=%t", containers), func(t *testing.T) {
			dir := t.TempDir()
			store := filepath.Join(dir, "store")
			root := filepath.Join(store, "workspaces")
			bin := filepath.Join(dir, "bin")
			if err := os.Mkdir(bin, 0700); err != nil {
				t.Fatal(err)
			}
			path := bin
			trace := filepath.Join(dir, "runtime-calls")
			image := ""
			if containers {
				// DOCKER_CONTEXT makes the client context unrecoverable.
				image = "'  image: alpine' '  variables: {DOCKER_CONTEXT: other}' "
				// Every OCI call must see a complete runtime record, including
				// the first pull/run before the deferred child has finished.
				quote := func(value string) string {
					return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
				}
				script := fmt.Sprintf(`#!/bin/sh
recorded=
for lease in %s/*/lease; do
  while IFS= read -r line; do
    case "$line" in *'"path":'*'/docker"'*) recorded=yes ;; esac
  done < "$lease"
done
[ "$recorded" = yes ] || exit 76
printf '%%s\n' "$*" >> %s
[ "$1" != run ] || exit 17
`, quote(root), quote(trace))
				if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			source := fmt.Sprintf(`generate:
  script:
    - "printf '%%s\\n' 'child:' %s'  script: exit 17' > child.yml"
  artifacts:
    paths: [child.yml]
bridge:
  needs: [generate]
  trigger:
    include:
      - artifact: child.yml
        job: generate
    strategy: mirror
`, image)
			if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
			call := func(args ...string) (int, []byte) {
				t.Helper()
				var out, stderr bytes.Buffer
				args = append(args, "--storage-root", store, "--format", "json")
				code := Execute(context.Background(), args, Options{
					Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &out, Stderr: &stderr,
					LookupEnv: func(name string) (string, bool) { return path, name == "PATH" },
				})
				if out.Len() == 0 {
					t.Fatalf("no response: code=%d stderr=%s", code, &stderr)
				}
				return code, out.Bytes()
			}
			code, output := call("run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml",
				"--runners=", "--shell", "/bin/sh", "--no-git-context", "--keep-failed-workspaces")
			var run struct{ Data engine.RunResult }
			if err := json.Unmarshal(output, &run); err != nil || code != 1 || len(run.Data.Children) != 1 {
				t.Fatalf("run: code=%d err=%v output=%s", code, err, output)
			}
			child := run.Data.Children[0]
			if len(child.Jobs) != 1 || len(child.Jobs[0].Attempts) != 1 || child.Jobs[0].Attempts[0].ExitCode != 17 {
				t.Fatalf("deferred child did not execute: %#v", child)
			}
			lease := filepath.Join(root, child.ID, "lease")
			mark, err := os.ReadFile(lease)
			if err != nil || containers != strings.HasPrefix(string(mark), "containers\n") {
				t.Fatalf("child lease: %q, %v", mark, err)
			}
			path = filepath.Join(dir, "no-runtime")
			if _, err := oci.FindRuntime("", path); err == nil {
				t.Fatal("pruning PATH unexpectedly has an OCI runtime")
			}
			if !containers {
				// Old leases have only this marker, not runtime records.
				// They must still require cleanup before deleting workspaces.
				if err := os.WriteFile(lease, []byte("containers\n"), 0600); err != nil {
					t.Fatal(err)
				}
				code, output := call("workspace", "prune")
				if code == 0 || !bytes.Contains(output, []byte("neither podman nor docker")) {
					t.Fatalf("legacy lease bypassed cleanup: code=%d output=%s", code, output)
				}
				if _, err := os.Stat(lease); err != nil {
					t.Fatalf("legacy lease removed without cleanup: %v", err)
				}
				if err := os.WriteFile(lease, mark, 0600); err != nil {
					t.Fatal(err)
				}
			}
			var callsBefore []byte
			if containers {
				callsBefore, err = os.ReadFile(trace)
				if err != nil {
					t.Fatal(err)
				}
				code, output := call("workspace", "prune")
				if code == 0 || !bytes.Contains(output, []byte("--confirm-stopped")) {
					t.Fatalf("unknown runtime context was not protected: code=%d output=%s", code, output)
				}
			}
			prune := func(wantKept int) workspace.PruneResult {
				t.Helper()
				args := []string{"workspace", "prune"}
				if containers {
					args = append(args, "--confirm-stopped")
				}
				code, output := call(args...)
				var result struct {
					Data struct {
						Kept int      `json:"kept_workspaces"`
						Runs []string `json:"removed_runs"`
					}
				}
				if err := json.Unmarshal(output, &result); err != nil || code != 0 || result.Data.Kept != wantKept {
					t.Fatalf("prune: code=%d err=%v output=%s", code, err, output)
				}
				return workspace.PruneResult{Kept: result.Data.Kept, Runs: result.Data.Runs}
			}
			prune(1)
			old := time.Now().Add(-keptWorkspaceRetention - time.Hour)
			if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
				if err == nil && strings.HasSuffix(entry.Name(), ".kept") {
					err = os.Chtimes(path, old, old)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			pruned := prune(0)
			if len(pruned.Runs) != 1 || pruned.Runs[0] != child.ID {
				t.Fatalf("expired child not pruned: %#v", pruned)
			}
			if _, err := os.Stat(lease); !os.IsNotExist(err) {
				t.Fatalf("child lease still exists: %v", err)
			}
			if containers {
				calls, err := os.ReadFile(trace)
				if err != nil || !bytes.Equal(calls, callsBefore) {
					t.Fatalf("prune invoked an unknown runtime context: %v\n%s", err, calls)
				}
			}
		})
	}
}

func TestCleanupOutlastedByRunDoesNotWarn(t *testing.T) {
	app := &application{options: Options{LookupEnv: func(string) (string, bool) { return "", false }}}
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		// Repeat, because select picks among ready cases at random.
		for range 20 {
			wait := app.pruneInterruptedRuns(t.Context(), settings.Settings{Workspace: dir, StorageRoot: filepath.Join(dir, "store")})
			time.Sleep(interruptedPruneTimeout + time.Second)
			if item, warned := wait(); warned {
				t.Fatalf("completed cleanup reported %+v", item)
			}
		}
	})
}

func TestRunCleansInterruptedRuns(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires POSIX shell and file leases")
	}
	for _, test := range []struct {
		name          string
		unknown       bool
		active        bool
		kept          bool
		args          []string
		runtimeStatus int
		wantCleaned   bool
		wantCalls     bool
		wantWarning   bool
	}{
		{name: "cleaned", wantCleaned: true, wantCalls: true},
		{name: "active", active: true},
		{name: "kept for inspection", kept: true},
		{name: "shared", args: []string{"--isolation", "shared"}},
		{name: "simulated", args: []string{"--simulate"}},
		{name: "unknown context", unknown: true, wantWarning: true},
		{name: "runtime failure", runtimeStatus: 1, wantCalls: true, wantWarning: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			store := filepath.Join(dir, "store")
			stale := filepath.Join(store, "workspaces", "interrupted")
			attempt := filepath.Join(stale, "job-a1-x")
			if err := os.MkdirAll(attempt, 0700); err != nil {
				t.Fatal(err)
			}
			docker, trace := filepath.Join(dir, "docker"), filepath.Join(dir, "runtime-calls")
			record, err := json.Marshal(engine.ContainerRuntime{Path: docker, ContextUnknown: test.unknown})
			if err != nil {
				t.Fatal(err)
			}
			files := map[string]string{
				filepath.Join(stale, "..", ".nod-workspaces"): "",
				filepath.Join(stale, "lease"):                 "containers\n" + string(record) + "\n",
				filepath.Join(dir, ".gitlab-ci.yml"):          "job: {script: echo done}",
				docker:                                        fmt.Sprintf("#!/bin/sh\necho \"$*\" >> '%s'\nexit %d\n", trace, test.runtimeStatus),
			}
			if test.kept {
				files[attempt+".kept"] = ""
			}
			for name, content := range files {
				if err := os.WriteFile(name, []byte(content), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if test.active {
				lease, err := os.OpenFile(filepath.Join(stale, "lease"), os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Close()
				if held, err := filelock.Try(lease); err != nil || !held {
					t.Fatalf("lease held = %v, %v", held, err)
				}
			}

			var out, stderr bytes.Buffer
			code := Execute(t.Context(), append([]string{
				"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--runners=", "--shell", "/bin/sh",
				"--no-git-context", "--storage-root", store, "--format", "json",
			}, test.args...), Options{
				Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &out, Stderr: &stderr,
				LookupEnv: func(string) (string, bool) { return "", false },
			})
			var response struct{ Diagnostics []workflow.Diagnostic }
			if err := json.Unmarshal(out.Bytes(), &response); err != nil || code != 0 {
				t.Fatalf("run = %d, %v\n%s\n%s", code, err, &out, &stderr)
			}
			warnings := 0
			for _, item := range response.Diagnostics {
				if item.Code == "cli.workspace.prune" && strings.Contains(item.Message, "nod workspace prune") {
					warnings++
				}
			}
			if warnings != 0 != test.wantWarning || warnings > 1 {
				t.Fatalf("diagnostics = %+v", response.Diagnostics)
			}
			if _, err := os.Stat(stale); os.IsNotExist(err) != test.wantCleaned {
				t.Fatalf("interrupted run cleaned = %v, want %v", os.IsNotExist(err), test.wantCleaned)
			}
			calls, err := os.ReadFile(trace)
			if (err == nil) != test.wantCalls || test.wantCalls && !strings.Contains(string(calls), "label=nod.run=interrupted") {
				t.Fatalf("runtime calls = %q, %v", calls, err)
			}
		})
	}
}
