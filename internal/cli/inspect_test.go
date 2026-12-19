package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/cli/logs"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
)

func TestInspectRetainedJobAndFullDependencies(t *testing.T) {
	dir := t.TempDir()
	var jobs, dependencies []string
	for i := 1; i <= 7; i++ {
		id := fmt.Sprintf("parallel %d/7", i)
		jobs = append(jobs, fmt.Sprintf(`{"id":%q,"command":%s}`, id, testCommand(t, "output")))
		dependencies = append(dependencies, fmt.Sprintf(`{"job":%q,"condition":"success"}`, id))
	}
	jobs = append(jobs, fmt.Sprintf(`{"id":"verify","description":"Verify all results","dependencies":[%s],"command":%s}`,
		strings.Join(dependencies, ","), testCommand(t, "output")))
	path := filepath.Join(dir, "nod.workflow.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"jobs":[`+strings.Join(jobs, ",")+`]}`), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "run")
	if code != 0 || !strings.Contains(stdout, "verify") || strings.Count(stdout, "Done") != 8 ||
		strings.Contains(stdout, "needs ") {
		t.Fatalf("run summary: %d %q %q", code, stdout, stderr)
	}
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	records, err := store.List("runs", time.Now())
	if err != nil || len(records) != 1 {
		t.Fatalf("stored runs: %v %v", records, err)
	}
	snapshot, err := readRunSnapshot(store, records[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	var selected engine.AttemptResult
	for _, job := range snapshot.Result.Jobs {
		if job.JobID == "verify" {
			selected = job.Attempts[0]
		}
	}
	if selected.ID == "" {
		t.Fatal("verify attempt missing")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{selected.ID[:8], selected.ID} {
		code, stdout, stderr = logInvocation(t, dir, "inspect", id)
		if code != 0 || stderr != "" || strings.Contains(stdout, "\nImage:") {
			t.Fatalf("inspect: %d %q %q", code, stdout, stderr)
		}
		for _, want := range []string{
			"Job: verify", "ID: " + selected.ID, "Run: " + snapshot.ID, "Status: success",
			"Attempt: 1", "Exit code: 0", "Duration: ", "Backend: local",
			"Description: Verify all results", "Needs:\n",
			"Log: nod log show " + selected.ID,
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("inspection missing %q:\n%s", want, stdout)
			}
		}
		for i := 1; i <= 7; i++ {
			if !strings.Contains(stdout, fmt.Sprintf("  - parallel %d/7 (on success)\n", i)) {
				t.Errorf("inspection lost dependency %d:\n%s", i, stdout)
			}
		}
	}
	code, stdout, stderr = logInvocation(t, dir, "inspect", selected.ID[:8], "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("JSON inspect: %d %q %q", code, stdout, stderr)
	}
	var result struct {
		Data ui.InspectContent `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if result.Data.ID != selected.ID || result.Data.RunID != snapshot.ID || result.Data.Attempt != selected ||
		result.Data.Job.ID != "verify" || len(result.Data.Job.Dependencies) != 7 ||
		result.Data.ArtifactManifestRetained || result.Data.Artifacts == nil ||
		strings.Contains(stdout, "NODRA_CLI_HELPER") || strings.Contains(stdout, `"command":{`) ||
		strings.Contains(stdout, `"image":`) {
		t.Fatalf("invalid or sensitive inspection: %s", stdout)
	}
	code, stdout, stderr = logInvocation(t, dir, "graph", snapshot.ID)
	if code != 0 || !strings.Contains(stdout, "parallel 1/7") || !strings.Contains(stdout, "│") {
		t.Fatalf("stored graph lost dependencies: %d %q %q", code, stdout, stderr)
	}
}

func TestInspectRetainsConfiguredImage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX executable")
	}
	dir := t.TempDir()
	runtimeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runtimeDir, "podman"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".gitlab-ci.yml")
	source := `variables:
  ALPINE_VERSION: "3.20"
image:
  name: "alpine:$ALPINE_VERSION"
  entrypoint: [""]
  pull_policy: never
  docker:
    platform: arm64/v8
    user: "1000:1000"
image-info:
  script: echo example
`
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	invoke := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := Execute(context.Background(), append([]string{"--storage-root", filepath.Join(dir, "state")}, args...), Options{
			Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
			LookupEnv: func(name string) (string, bool) {
				if name == "PATH" {
					return runtimeDir, true
				}
				return "", false
			},
		})
		return code, stdout.String(), stderr.String()
	}
	checkGraph := func(output string) {
		t.Helper()
		var graph struct {
			Data engine.RunSnapshot `json:"data"`
		}
		if err := json.Unmarshal([]byte(output), &graph); err != nil {
			t.Fatal(err)
		}
		if len(graph.Data.Plan.Jobs) != 1 || graph.Data.Plan.Jobs[0].Image != "alpine:3.20" {
			t.Fatalf("graph image = %s", output)
		}
		options := graph.Data.Plan.Jobs[0].ImageOptions
		if options == nil || options.Platform != "arm64/v8" || options.User != "1000:1000" ||
			!options.ShellStdin || len(options.PullPolicy) != 1 || options.PullPolicy[0] != "never" {
			t.Fatalf("graph image options = %+v", options)
		}
	}
	code, stdout, stderr := invoke("graph", "--frontend", "gitlab", "--file", path, "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("current graph: %d %q %q", code, stdout, stderr)
	}
	checkGraph(stdout)

	code, stdout, stderr = invoke("run", "--frontend", "gitlab", "--file", path, "--offline", "--workspace-seed", "copy", "--format", "json")
	if code != 0 || !onlyCommandPreviews(stderr) {
		t.Fatalf("run: %d %q %q", code, stdout, stderr)
	}
	var result struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data.Jobs) != 1 || len(result.Data.Jobs[0].Attempts) != 1 {
		t.Fatalf("run attempts: %s", stdout)
	}
	attemptID := result.Data.Jobs[0].Attempts[0].ID
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = logInvocation(t, dir, "inspect", attemptID)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "\nImage: alpine:3.20\n") ||
		!strings.Contains(stdout, "\nImage user: 1000:1000\n") || !strings.Contains(stdout, "\nImage pull policy: never\n") {
		t.Fatalf("text inspect: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "inspect", attemptID, "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("JSON inspect: %d %q %q", code, stdout, stderr)
	}
	var inspected struct {
		Data ui.InspectContent `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &inspected); err != nil {
		t.Fatal(err)
	}
	if inspected.Data.Job.Image != "alpine:3.20" || !strings.Contains(stdout, `"image":"alpine:3.20"`) {
		t.Fatalf("JSON inspect image: %s", stdout)
	}
	code, stdout, stderr = logInvocation(t, dir, "graph", result.Data.ID, "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("stored graph: %d %q %q", code, stdout, stderr)
	}
	checkGraph(stdout)
}

func TestInspectSelectsExactRetryAttempt(t *testing.T) {
	dir := t.TempDir()
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"build","retries":1,"command":%s}]}`, testCommand(t, "output-failure"))
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "run", "--format", "json")
	if code != 1 {
		t.Fatalf("run: %d %q %q", code, stdout, stderr)
	}
	var run struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &run); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range run.Data.Jobs[0].Attempts {
		code, stdout, stderr := logInvocation(t, dir, "inspect", attempt.ID[:8], "--format", "json")
		if code != 0 || stderr != "" {
			t.Fatalf("inspect retry: %d %q %q", code, stdout, stderr)
		}
		var result struct {
			Data ui.InspectContent `json:"data"`
		}
		if err := json.Unmarshal([]byte(stdout), &result); err != nil {
			t.Fatal(err)
		}
		if result.Data.Attempt != attempt || result.Data.Status != engine.StatusFailed || result.Data.Job.Retries != 1 {
			t.Fatalf("wrong retry details: %s", stdout)
		}
	}
}

func TestInspectNestedChildPipelineAttempt(t *testing.T) {
	dir := t.TempDir()
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"bridge","trigger":{"strategy":"mirror","workflow":{
		"version":1,"jobs":[{"id":"child-bridge","trigger":{"strategy":"mirror","workflow":{
			"version":1,"jobs":[{"id":"grandchild-job","command":%s}]
		}}}]
	}}}]}`, testCommand(t, "output"))
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "run", "--format", "json")
	if code != 0 {
		t.Fatalf("run: %d %q %q", code, stdout, stderr)
	}
	var result struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data.Children) != 1 || len(result.Data.Children[0].Children) != 1 ||
		len(result.Data.Children[0].Children[0].Jobs) != 1 {
		t.Fatalf("nested child result missing: %s", stdout)
	}
	child := result.Data.Children[0].Children[0]
	attempt := child.Jobs[0].Attempts[0]
	code, stdout, stderr = logInvocation(t, dir, "inspect", attempt.ID, "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("inspect child attempt: %d %q %q", code, stdout, stderr)
	}
	var inspected struct {
		Data ui.InspectContent `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &inspected); err != nil {
		t.Fatal(err)
	}
	if inspected.Data.RunID != child.ID || inspected.Data.Job.ID != "grandchild-job" ||
		inspected.Data.Attempt != attempt {
		t.Fatalf("inspected wrong nested attempt: %s", stdout)
	}
}

func TestInspectListsPublishedArtifacts(t *testing.T) {
	dir := t.TempDir()
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"build","command":%s,"artifacts":{"paths":["touched"]}}]}`, testCommand(t, "touch"))
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "run", "--format", "json")
	if code != 0 || !onlyCommandPreviews(stderr) {
		t.Fatalf("run: %d %q %q", code, stdout, stderr)
	}
	var run struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &run); err != nil {
		t.Fatal(err)
	}
	attempt := run.Data.Jobs[0].Attempts[0]
	code, stdout, stderr = logInvocation(t, dir, "inspect", attempt.ID, "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("inspect: %d %q %q", code, stdout, stderr)
	}
	var inspected struct {
		Data ui.InspectContent `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &inspected); err != nil {
		t.Fatal(err)
	}
	if !inspected.Data.ArtifactManifestRetained || len(inspected.Data.Artifacts) != 1 ||
		inspected.Data.Artifacts[0] != (ui.ArtifactFile{Path: "touched", Size: 0}) {
		t.Fatalf("artifact metadata missing or incorrect: %s", stdout)
	}
	code, stdout, stderr = logInvocation(t, dir, "inspect", attempt.ID, "--format", "text")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Artifacts:\n  - touched (0 bytes)") {
		t.Fatalf("text artifact inspection: %d %q %q", code, stdout, stderr)
	}
}

func TestInspectIDAndStoredDataErrors(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{}, {"ab", "cd"}, {"a"}, {"../outside"}, {"zz"}, {"abcdef01"}} {
		code, stdout, _ := logInvocation(t, dir, append([]string{"inspect", "--format", "json"}, args...)...)
		if code != 2 {
			t.Fatalf("inspect %v: %d %s", args, code, stdout)
		}

		document(t, stdout, code)
	}
	for _, test := range []struct {
		name     string
		metadata string
		run      string
		want     string
	}{
		{"corrupt metadata", `"invalid"`, "", "decode stored job metadata"},
		{"invalid metadata", `{}`, "", "invalid stored job metadata"},
		{"corrupt run", "", `{`, "decode stored graph"},
		{"invalid run", "", `{"version":2}`, "invalid stored graph"},
		{"missing job", "", `{"version":1,"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","plan":{"jobs":[]}}`, "missing from stored run plan"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			runID := strings.Repeat("a", 32)
			identity := engine.JobIdentity{RunID: runID, JobID: "build", Attempt: 1}
			metadata := []byte(test.metadata)
			if test.metadata == "" {
				var err error
				metadata, err = json.Marshal(logs.Metadata{RunID: runID, Job: "build", Attempt: 1, Status: engine.StatusSuccess})
				if err != nil {
					t.Fatal(err)
				}
			}
			store, err := storelocal.Open(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			_, err = storage.Publish(store, storage.Record{
				Version: 1, Kind: "logs", ID: identity.AttemptID(), Created: time.Now(), Metadata: metadata,
			}, strings.NewReader(""))
			if err != nil {
				t.Fatal(err)
			}
			if test.run != "" {
				if _, err := storage.Publish(store, storage.Record{
					Version: 1, Kind: "runs", ID: runID, Created: time.Now(),
				}, strings.NewReader(test.run)); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			code, stdout, _ := logInvocation(t, dir, "inspect", identity.AttemptID(), "--format", "json")
			if code != 3 || !strings.Contains(stdout, test.want) {
				t.Fatalf("inspect: %d %s", code, stdout)
			}
		})
	}
}

func TestInspectAttemptBeforeRunFinishesAndAfterExpiry(t *testing.T) {
	dir := t.TempDir()
	runID := strings.Repeat("a", 32)
	identity := engine.JobIdentity{RunID: runID, JobID: "build", Attempt: 1}
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := json.Marshal(engine.RunSnapshot{
		Version: 1, ID: runID,
		Plan: engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "build", Backend: "local"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Publish(store, storage.Record{
		Version: 1, Kind: "runs", ID: runID, Created: time.Now(),
	}, strings.NewReader(string(snapshot))); err != nil {
		t.Fatal(err)
	}
	metadata, err := json.Marshal(logs.Metadata{
		RunID: runID, Job: "build", Attempt: 1, Status: engine.StatusSuccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := storage.Publish(store, storage.Record{
		Version: 1, Kind: "logs", ID: identity.AttemptID(), Created: time.Now().Add(-31 * 24 * time.Hour),
		Expires: time.Now().Add(logs.Retention), Metadata: metadata,
	}, strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "inspect", identity.AttemptID()[:2])
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Status: success") ||
		!strings.Contains(stdout, "Needs: none") || !strings.Contains(stdout, "Artifact manifest: unavailable") ||
		strings.Contains(stdout, "Duration:") || strings.Contains(stdout, "\nImage:") {
		t.Fatalf("inspect before run finishes: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "inspect", identity.AttemptID(), "--format", "json")
	if code != 0 || stderr != "" || strings.Contains(stdout, `"image":`) {
		t.Fatalf("inspect legacy snapshot: %d %q %q", code, stdout, stderr)
	}
	expireStoredRecord(t, filepath.Join(dir, "state"), record, time.Now().Add(-time.Hour))
	code, stdout, stderr = logInvocation(t, dir, "inspect", identity.AttemptID(), "--format", "json")
	if code != 2 || !strings.Contains(stdout, "not found or expired") {
		t.Fatalf("inspect expired attempt: %d %q %q", code, stdout, stderr)
	}
}

func TestInspectChildAttemptBeforeRootRunFinishes(t *testing.T) {
	dir := t.TempDir()
	const rootID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const childID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	identity := engine.JobIdentity{RunID: childID, JobID: "child", Attempt: 1}
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	childPlan := engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "child", Backend: "local"}}}
	snapshot, err := json.Marshal(engine.RunSnapshot{
		Version: 1, ID: rootID,
		Plan: engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "bridge", Child: &childPlan}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Publish(store, storage.Record{
		Version: 1, Kind: "runs", ID: rootID, Created: time.Now(),
	}, strings.NewReader(string(snapshot))); err != nil {
		t.Fatal(err)
	}
	metadata, err := json.Marshal(logs.Metadata{
		RunID: childID, RootRunID: rootID, RunPath: []string{"bridge"},
		Job: "child", Attempt: 1, Status: engine.StatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Publish(store, storage.Record{
		Version: 1, Kind: "logs", ID: identity.AttemptID(), Created: time.Now(), Metadata: metadata,
	}, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	content, err := inspectJob(context.Background(), store, identity.AttemptID())
	if err != nil {
		t.Fatal(err)
	}
	if content.RunID != childID || content.Job.ID != "child" || content.Status != engine.StatusRunning {
		t.Fatalf("inspected child attempt = %#v", content)
	}
}

func TestInspectLegacyChildAttemptFindsRootRun(t *testing.T) {
	dir := t.TempDir()
	const rootID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const childID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const grandchildID = "cccccccccccccccccccccccccccccccc"
	identity := engine.JobIdentity{RunID: grandchildID, JobID: "grandchild", Attempt: 1}
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	attempt := engine.AttemptResult{ID: identity.AttemptID(), Number: 1, ExitCode: 0}
	snapshot, err := json.Marshal(engine.RunSnapshot{
		Version: 1, ID: rootID,
		Plan: engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "bridge"}}},
		Result: &engine.RunResult{
			ID: rootID,
			Children: []engine.RunResult{{
				ID: childID, ParentRunID: rootID, ParentJobID: "bridge",
				Jobs: []engine.JobRunResult{{JobID: "child-bridge", Status: engine.StatusSuccess}},
				Children: []engine.RunResult{{
					ID: grandchildID, ParentRunID: childID, ParentJobID: "child-bridge",
					Jobs: []engine.JobRunResult{{
						JobID: "grandchild", Status: engine.StatusSuccess,
						Attempts: []engine.AttemptResult{attempt},
					}},
				}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Publish(store, storage.Record{
		Version: 1, Kind: "runs", ID: rootID, Created: time.Now(),
	}, strings.NewReader(string(snapshot))); err != nil {
		t.Fatal(err)
	}
	metadata, err := json.Marshal(logs.Metadata{
		RunID: grandchildID, Job: "grandchild", Attempt: 1, Status: engine.StatusSuccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Publish(store, storage.Record{
		Version: 1, Kind: "logs", ID: identity.AttemptID(), Created: time.Now(), Metadata: metadata,
	}, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	content, err := inspectJob(context.Background(), store, identity.AttemptID())
	if err != nil {
		t.Fatal(err)
	}
	if content.RunID != grandchildID || content.Job.ID != "grandchild" || content.Attempt != attempt {
		t.Fatalf("inspected legacy child attempt = %#v", content)
	}
}

func TestInspectAmbiguousPrefix(t *testing.T) {
	dir := t.TempDir()
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"aaa" + strings.Repeat("0", 61), "aab" + strings.Repeat("0", 61)}
	for _, id := range ids {
		if _, err := storage.Publish(store, storage.Record{
			Version: 1, Kind: "logs", ID: id, Created: time.Now(),
		}, strings.NewReader("")); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "inspect", "aa", "--format", "json")
	if code != 2 || !strings.Contains(stdout, "ambiguous ID prefix") ||
		!strings.Contains(stdout, ids[0]) || !strings.Contains(stdout, ids[1]) {
		t.Fatalf("inspect ambiguous prefix: %d %q %q", code, stdout, stderr)
	}
}
