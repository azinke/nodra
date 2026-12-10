package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
)

func TestRetryUsesLatestMatchingRunAndSupportsExplicitSource(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	source := fmt.Sprintf(`{"version":1,"jobs":[
		{"id":"build","command":%s},
		{"id":"test","command":%s},
		{"id":"publish","command":%s,"manual":true}
	]}`, testCommand(t, "success"), testCommand(t, "failure"), testCommand(t, "success"))
	path := filepath.Join(dir, "nod.workflow.json")
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int, engine.RunResult) {
		t.Helper()
		code, output, stderr := retryInvocation(t, dir, state, args...)
		if !onlyCommandPreviews(stderr) {
			t.Fatalf("stderr for %v: %s", args, stderr)
		}
		doc := document(t, output, code)
		data, err := json.Marshal(doc["data"])
		if err != nil {
			t.Fatal(err)
		}
		var result engine.RunResult
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		return code, result
	}

	firstCode, first := run("run", "--file", path, "--format", "json")
	if firstCode != 1 || first.Jobs[0].Status != engine.StatusSuccess ||
		first.Jobs[1].Status != engine.StatusFailed || first.Jobs[2].Status != engine.StatusManual {
		t.Fatalf("first run = %#v (code %d)", first, firstCode)
	}
	secondCode, second := run("run", "--file", path, "--retry", "--format", "json")
	if secondCode != 1 || second.ID == first.ID || second.Jobs[0].Status != engine.StatusReused ||
		second.Jobs[0].ReusedFrom != first.ID || second.Jobs[1].Status != engine.StatusFailed ||
		second.Jobs[2].Status != engine.StatusManual {
		t.Fatalf("retry from latest = %#v (code %d)", second, secondCode)
	}
	thirdCode, third := run("run", "--file", path, "--retry", "--approve", "publish", "--format", "json")
	if thirdCode != 1 || third.ID == second.ID || third.Jobs[0].Status != engine.StatusReused ||
		third.Jobs[0].ReusedFrom != second.ID || third.Jobs[1].Status != engine.StatusFailed ||
		third.Jobs[2].Status != engine.StatusSuccess {
		t.Fatalf("retry chain = %#v (code %d)", third, thirdCode)
	}
	fourthCode, fourth := run("run", "--file", path, "--retry-from", first.ID, "--format", "json")
	if fourthCode != 1 || fourth.ID == first.ID || fourth.Jobs[0].Status != engine.StatusReused ||
		fourth.Jobs[0].ReusedFrom != first.ID || fourth.Jobs[2].Status != engine.StatusManual {
		t.Fatalf("explicit retry source = %#v (code %d)", fourth, fourthCode)
	}
	freshCode, fresh := run("run", "--file", path, "--format", "json")
	if freshCode != 1 || fresh.ID == fourth.ID || fresh.Jobs[0].Status != engine.StatusSuccess ||
		fresh.Jobs[0].ReusedFrom != "" {
		t.Fatalf("ordinary run was not fresh: %#v (code %d)", fresh, freshCode)
	}

	store, err := storelocal.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := readRunSnapshot(store, third.ID)
	closeErr := store.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("read retry snapshot: %v / %v", err, closeErr)
	}
	if snapshot.RetryOf != second.ID || snapshot.Frontend != "json" ||
		snapshot.WorkflowIdentity != path || snapshot.ExecutionFingerprint == "" {
		t.Fatalf("retry lineage = %#v", snapshot)
	}
}

func TestRetryRejectsChangedWorkflowAndMissingHistory(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	path := filepath.Join(dir, "nod.workflow.json")
	firstSource := fmt.Sprintf(`{"version":1,"jobs":[{"id":"publish","command":%s,"manual":true}]}`, testCommand(t, "success"))
	if err := os.WriteFile(path, []byte(firstSource), 0600); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := retryInvocation(t, dir, state, "run", "--file", path, "--format", "json"); code != 1 || !onlyCommandPreviews(stderr) {
		t.Fatalf("initial run: code=%d output=%s stderr=%s", code, output, stderr)
	}
	changedSource := fmt.Sprintf(`{"version":1,"jobs":[{"id":"publish","command":%s,"manual":true}]}`, testCommand(t, "output"))
	if err := os.WriteFile(path, []byte(changedSource), 0600); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := retryInvocation(t, dir, state, "run", "--file", path, "--format", "json"); code != 1 || !onlyCommandPreviews(stderr) {
		t.Fatalf("changed fresh run: code=%d output=%s stderr=%s", code, output, stderr)
	}
	if err := os.WriteFile(path, []byte(firstSource), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := retryInvocation(t, dir, state, "run", "--file", path, "--retry", "--format", "json")
	if code != 2 || stderr != "" || !strings.Contains(output, "execution context changed") {
		t.Fatalf("changed workflow retry: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestRetryRejectsChangedWorkspaceFiles(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	path := filepath.Join(dir, "nod.workflow.json")
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"publish","command":%s,"manual":true}]}`, testCommand(t, "success"))
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := retryInvocation(t, dir, state, "run", "--file", path, "--format", "json"); code != 1 || !onlyCommandPreviews(stderr) {
		t.Fatalf("initial run: code=%d output=%s stderr=%s", code, output, stderr)
	}
	if err := os.WriteFile(filepath.Join(dir, "source.txt"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := retryInvocation(t, dir, state, "run", "--file", path, "--retry", "--format", "json")
	if code != 2 || stderr != "" || !strings.Contains(output, "execution context changed") {
		t.Fatalf("changed workspace retry: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestWorkspaceDigestIncludesNestedSourcesAndExcludesState(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	paths := []string{
		filepath.Join(dir, ".git", "HEAD"),
		filepath.Join(dir, "nested", ".git", "HEAD"),
		filepath.Join(dir, "nested", "source"),
		filepath.Join(dir, "ignored", "generated"),
		filepath.Join(state, "record"),
	}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("before"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	digest := func() string {
		t.Helper()
		result, err := workspaceDigest(context.Background(), dir, state)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	before := digest()
	if err := os.WriteFile(paths[4], []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if after := digest(); after != before {
		t.Fatal("excluded storage changed the workspace digest")
	}
	for _, path := range paths[:4] {
		if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
		after := digest()
		if after == before {
			t.Fatalf("change to %s was not detected", path)
		}
		before = after
	}
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0700); err != nil {
		t.Fatal(err)
	}
	if after := digest(); after == before {
		t.Fatal("new empty directory was not detected")
	}
}

func TestWorkspaceDigestHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := workspaceDigest(ctx, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("workspace digest cancellation: %v", err)
	}
}

func TestRetryPreservesArtifactProvenanceAcrossRetries(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	path := filepath.Join(dir, "nod.workflow.json")
	source := fmt.Sprintf(`{"version":1,"jobs":[
		{"id":"build","command":%s,"artifacts":{"paths":["out/"]}},
		{"id":"test","command":%s,"dependencies":[{"job":"build"}],"artifacts":{"producers":["build"]}}
	]}`, testCommand(t, "artifacts"), testCommand(t, "verify-artifacts-failure"))
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) engine.RunResult {
		t.Helper()
		code, output, stderr := retryInvocation(t, dir, state, args...)
		if code != 1 || !onlyCommandPreviews(stderr) {
			t.Fatalf("run %v: code=%d output=%s stderr=%s", args, code, output, stderr)
		}
		doc := document(t, output, code)
		data, err := json.Marshal(doc["data"])
		if err != nil {
			t.Fatal(err)
		}
		var result engine.RunResult
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := run("run", "--file", path, "--format", "json")
	second := run("run", "--file", path, "--retry", "--format", "json")
	third := run("run", "--file", path, "--retry", "--format", "json")
	for _, current := range []engine.RunResult{second, third} {
		if current.Jobs[0].Status != engine.StatusReused ||
			current.Jobs[0].ArtifactRunID != first.ID ||
			current.Jobs[0].ArtifactAttempt != first.Jobs[0].ArtifactAttempt ||
			current.Jobs[1].Status != engine.StatusFailed {
			t.Fatalf("retry did not preserve the original artifact: %#v", current.Jobs)
		}
	}
}

func TestRetryWithoutHistoryFailsClearly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nod.workflow.json")
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"publish","command":%s,"manual":true}]}`, testCommand(t, "success"))
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := retryInvocation(t, dir, filepath.Join(dir, "state"), "run", "--file", path, "--retry", "--format", "json")
	if code != 2 || stderr != "" || !strings.Contains(output, "no previous run exists") {
		t.Fatalf("retry without history: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestRetryWarnsAboutSharedWorkspaceOutputs(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	path := filepath.Join(dir, "nod.workflow.json")
	source := fmt.Sprintf(`{"version":1,"jobs":[
		{"id":"build","command":%s},
		{"id":"publish","command":%s,"manual":true}
	]}`, testCommand(t, "success"), testCommand(t, "success"))
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"run", "--file", path, "--isolation", "shared", "--concurrency", "1", "--format", "json"}
	if code, output, stderr := retryInvocation(t, dir, state, args...); code != 1 || !onlyCommandPreviews(stderr) {
		t.Fatalf("initial run: code=%d output=%s stderr=%s", code, output, stderr)
	}
	args = append(args, "--retry", "--approve", "publish")
	code, output, stderr := retryInvocation(t, dir, state, args...)
	if code != 0 || !onlyCommandPreviews(stderr) || !strings.Contains(output, "retry.shared_workspace") {
		t.Fatalf("shared workspace retry: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestFingerprintFailureDoesNotPreventOrdinaryRun(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	store, err := storelocal.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	scope := storeScope(settings.Settings{Workspace: dir})
	idDigest := sha256.Sum256([]byte(scope))
	_, err = storage.Publish(store, storage.Record{
		Version: 1, Kind: "retrykeys", ID: hex.EncodeToString(idDigest[:]), Created: time.Now().UTC(),
	}, bytes.NewReader([]byte("invalid key")))
	closeErr := store.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("seed invalid retry key: %v / %v", err, closeErr)
	}
	path := filepath.Join(dir, "nod.workflow.json")
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"build","command":%s}]}`, testCommand(t, "success"))
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := retryInvocation(t, dir, state, "run", "--file", path, "--format", "json")
	if code != 0 || !onlyCommandPreviews(stderr) || !strings.Contains(output, "retry validation is unavailable") {
		t.Fatalf("ordinary run with unavailable retry validation: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func retryInvocation(t *testing.T, dir, state string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr strings.Builder
	code := Execute(context.Background(), append([]string{"--storage-root", state}, args...), Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"),
		Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	return code, stdout.String(), stderr.String()
}
