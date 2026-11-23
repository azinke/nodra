package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storagelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/transfer"
	"github.com/azinke/nodra/pkg/workflow"
)

type replayFixtureSource struct{}

func (replayFixtureSource) RestoreProjectArtifacts(_ context.Context, _ workflow.ProjectArtifact, root string) error {
	return os.WriteFile(filepath.Join(root, "package.txt"), []byte("recorded package"), 0600)
}

func (fixture replayFixtureSource) RestoreProjectArtifactsWithVariables(ctx context.Context, source workflow.ProjectArtifact, root string) (map[string]string, error) {
	return map[string]string{"VERSION": "recorded version"}, fixture.RestoreProjectArtifacts(ctx, source, root)
}

func TestCLIReplaysProjectArtifactsOfflineWithoutCredentialAccess(t *testing.T) {
	dir, invoke := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": `job:
  needs: [{project: group/project, job: package, ref: main, artifacts: true}]
  script:
    - test "$VERSION" = "recorded version"
    - test "$(cat package.txt)" = "recorded package"
`,
		"user.yaml": "version: 1\nartifact_source: gitlab\nartifact_token_env: NO_CREDENTIAL_IN_OFFLINE_TEST\n",
	})
	store, err := storagelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const runID = "0123456789abcdef0123456789abcdef"
	scope := storeScope(settings.Settings{Workspace: dir})
	recorder, err := transfer.RecordProjectArtifacts(store, scope, runID, artifact.DefaultLimits(), replayFixtureSource{})
	if err != nil {
		t.Fatal(err)
	}
	source := workflow.ProjectArtifact{Project: "group/project", Ref: "main", JobID: "package"}
	if err := recorder.RestoreProjectArtifacts(t.Context(), source, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := json.Marshal(engine.RunSnapshot{Version: 1, ID: runID, Scope: scope, Result: &engine.RunResult{ID: runID, Outcome: engine.OutcomeSuccess}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Publish(store, storage.Record{Version: 1, Kind: "runs", ID: runID, Created: store.Now()}, bytes.NewReader(snapshot)); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := invoke("run", "--offline", "--artifact-from", runID)
	if code != 0 || !bytes.Contains(stdout, []byte(`"outcome":"success"`)) && !bytes.Contains(stdout, []byte(`"outcome": "success"`)) {
		t.Fatalf("run exit = %d\nstdout = %s\nstderr = %s", code, stdout, stderr)
	}
}
