package transfer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/artifact"
	storagelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/workflow"
)

type recordingTestSource struct {
	value string
	calls int
}

func (source *recordingTestSource) RestoreProjectArtifacts(ctx context.Context, item workflow.ProjectArtifact, root string) error {
	_, err := source.RestoreProjectArtifactsWithVariables(ctx, item, root)
	return err
}

func (source *recordingTestSource) RestoreProjectArtifactsWithVariables(_ context.Context, _ workflow.ProjectArtifact, root string) (map[string]string, error) {
	source.calls++
	if err := os.WriteFile(filepath.Join(root, "package"), []byte(source.value), 0600); err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink("package", filepath.Join(root, "latest")); err != nil {
			return nil, err
		}
	}
	return map[string]string{"PACKAGE_VERSION": source.value}, nil
}

func TestRecordedProjectArtifactsReplayExactRunAndWorkspace(t *testing.T) {
	store, err := storagelocal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const runID, otherRun = "0123456789abcdef0123456789abcdef", "abcdef0123456789abcdef0123456789"
	const scope = "test workspace"
	ref := workflow.ProjectArtifact{Project: "group/project", Ref: "main", JobID: "build"}
	source := &recordingTestSource{value: "original"}
	recorder, err := RecordProjectArtifacts(store, scope, runID, artifact.DefaultLimits(), source)
	if err != nil {
		t.Fatal(err)
	}
	check := func(restorer *RecordedProjectArtifacts) {
		t.Helper()
		root := t.TempDir()
		variables, err := restorer.RestoreProjectArtifactsWithVariables(t.Context(), ref, root)
		if err != nil || variables["PACKAGE_VERSION"] != "original" {
			t.Fatalf("variables = %v, %v", variables, err)
		}
		if got, err := os.ReadFile(filepath.Join(root, "package")); err != nil || string(got) != "original" {
			t.Fatalf("package = %q, %v", got, err)
		}
		if target, err := os.Readlink(filepath.Join(root, "latest")); runtime.GOOS != "windows" && (err != nil || target != "package") {
			t.Fatalf("latest -> %q, %v", target, err)
		}
	}
	check(recorder)
	source.value = "new remote version"
	check(recorder)
	replay, err := ReplayProjectArtifacts(store, scope, runID, artifact.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	check(replay)
	if source.calls != 1 {
		t.Fatalf("recording called provider %d times", source.calls)
	}
	for _, pair := range [][2]string{{"another workspace", runID}, {scope, otherRun}} {
		replay, err := ReplayProjectArtifacts(store, pair[0], pair[1], artifact.DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if err := replay.RestoreProjectArtifacts(t.Context(), ref, t.TempDir()); err == nil || !strings.Contains(err.Error(), "not recorded") {
			t.Fatalf("replay from different scope or run = %v", err)
		}
	}
	bounded, err := ReplayProjectArtifacts(store, scope, runID, artifact.Limits{Files: 1, FileBytes: 2, TotalBytes: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := bounded.RestoreProjectArtifacts(t.Context(), ref, t.TempDir()); !errors.Is(err, artifact.ErrLimit) {
		t.Fatalf("replay ignored current limits: %v", err)
	}
}
