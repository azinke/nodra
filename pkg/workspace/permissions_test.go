package workspace

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

type permissionTestBackend struct {
	rootMode os.FileMode
	fileMode os.FileMode
}

func (*permissionTestBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (*permissionTestBackend) NeedsWritableWorkspace(job workflow.Job) bool {
	return job.Action.Image != ""
}

func (backend *permissionTestBackend) Execute(_ context.Context, invocation engine.JobInvocation, _ engine.JobOutput) (engine.JobResult, error) {
	root, err := os.Stat(invocation.Workspace)
	if err != nil {
		return engine.JobResult{}, err
	}
	file, err := os.Stat(filepath.Join(invocation.Workspace, "input"))
	if err != nil {
		return engine.JobResult{}, err
	}
	backend.rootMode = root.Mode().Perm()
	backend.fileMode = file.Mode().Perm()
	return engine.JobResult{}, nil
}

func TestLocalAndContainerWorkspaceModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are not supported")
	}
	for _, test := range []struct {
		name, image        string
		rootMode, fileMode os.FileMode
	}{
		{name: "local", rootMode: 0700, fileMode: 0600},
		{name: "container", image: "image", rootMode: 0777, fileMode: 0666},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := t.TempDir()
			input := filepath.Join(source, "input")
			writeFile(t, input, "source")
			if err := os.Chmod(input, 0600); err != nil {
				t.Fatal(err)
			}
			manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "scratch"), Source: source, DeferredSources: true})
			backend := &permissionTestBackend{}
			runner, err := engine.New(engine.Options{Workspaces: manager, Sources: manager, Backends: map[string]engine.Backend{"test": backend}})
			if err != nil {
				t.Fatal(err)
			}
			graph, err := workflow.New([]workflow.Job{{ID: "job", Action: workflow.Command{Path: "test", Image: test.image}}})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			plan, err := runner.Plan(ctx, engine.PlanRequest{Workflow: graph, Backend: "test"})
			if err != nil || plan.Plan == nil {
				t.Fatalf("plan: %#v, %v", plan, err)
			}
			result, err := runner.Run(ctx, plan.Plan, engine.RunOptions{})
			if err != nil || result.Outcome != engine.OutcomeSuccess {
				t.Fatalf("run: %#v, %v", result, err)
			}
			if backend.rootMode != test.rootMode || backend.fileMode != test.fileMode {
				t.Fatalf("workspace modes = %04o/%04o, want %04o/%04o", backend.rootMode, backend.fileMode, test.rootMode, test.fileMode)
			}
		})
	}
}

func TestPrepareExecutionPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are not supported")
	}
	source := t.TempDir()
	for _, file := range []struct {
		name string
		mode os.FileMode
	}{
		{".git/info/exclude", 0600},
		{"src/plain", 0400},
		{"src/executable", 0700},
	} {
		path := filepath.Join(source, file.name)
		writeFile(t, path, "source")
		if err := os.Chmod(path, file.mode); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(t.TempDir(), "outside")
	writeFile(t, outside, "outside")
	if err := os.Chmod(outside, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(source, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(source, "linked-dir")); err != nil {
		t.Fatal(err)
	}
	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "scratch"), Source: source, DeferredSources: true})
	ctx := context.Background()
	identity := engine.JobIdentity{RunID: "permissions", JobID: "job", Attempt: 1}
	ws := prepare(t, manager, identity.RunID, identity.JobID, identity.Attempt)
	defer manager.Finish(ctx, identity.RunID)
	defer ws.Release(ctx, false)
	if err := manager.PrepareSources(ctx, engine.JobInvocation{Identity: identity, Workspace: ws.Path()}, engine.JobOutput{}); err != nil {
		t.Fatal(err)
	}
	restricted := filepath.Join(ws.Path(), "restricted")
	if err := os.Mkdir(restricted, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(restricted, "file"), "restricted")
	if err := os.Chmod(restricted, 0000); err != nil {
		t.Fatal(err)
	}
	preparer := ws.(engine.WorkspaceExecutionPreparer)
	if err := preparer.PrepareExecution(ctx); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(ws.Path(), "restored")
	writeFile(t, restored, "artifact")
	if err := os.Chmod(restored, 0600); err != nil {
		t.Fatal(err)
	}
	if err := preparer.PrepareExecution(ctx); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		path string
		mode os.FileMode
	}{
		{filepath.Join(ws.Path(), ".git", "info"), 0777},
		{filepath.Join(ws.Path(), ".git", "info", "exclude"), 0666},
		{filepath.Join(ws.Path(), "src", "plain"), 0666},
		{filepath.Join(ws.Path(), "src", "executable"), 0777},
		{restricted, 0777},
		{filepath.Join(restricted, "file"), 0666},
		{restored, 0666},
		{filepath.Join(source, ".git", "info", "exclude"), 0600},
		{outside, 0600},
	} {
		info, err := os.Stat(check.path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != check.mode {
			t.Errorf("%s mode = %04o, want %04o", check.path, got, check.mode)
		}
	}
}

func TestPrepareExecutionRejectsHardLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are not supported")
	}
	ctx := context.Background()
	manager := newManager(t, Options{Root: filepath.Join(t.TempDir(), "scratch"), Seed: SeedEmpty})
	ws := prepare(t, manager, "hardlink", "job", 1)
	defer manager.Finish(ctx, "hardlink")
	defer ws.Release(ctx, false)
	outside := filepath.Join(t.TempDir(), "outside")
	writeFile(t, outside, "outside")
	if err := os.Chmod(outside, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(ws.Path(), "link")); err != nil {
		t.Fatal(err)
	}
	if err := ws.(engine.WorkspaceExecutionPreparer).PrepareExecution(ctx); err == nil {
		t.Fatal("accepted a hard link to an external file")
	}
	info, err := os.Stat(outside)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("external file changed: %v, %v", info, err)
	}
}
