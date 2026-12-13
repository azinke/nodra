package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestGraphDiagnosticVisibility(t *testing.T) {
	dir := t.TempDir()
	config := "job:\n  script: echo ok\n  tags: [missing-runner]\n  retry: {max: 1, when: scheduler_failure}\n"
	path := filepath.Join(dir, ".gitlab-ci.yml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	runners := "runners:\n  shell:\n    executor: shell\n    concurrency: 1\n    tags: [configured]\n"
	if err := os.WriteFile(filepath.Join(dir, "runners.yaml"), []byte(runners), 0600); err != nil {
		t.Fatal(err)
	}
	current := []string{"--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--runners", "runners.yaml"}
	code, stdout, stderr := logInvocation(t, dir, append([]string{"graph", "--format", "json"}, current...)...)
	if code != 0 || stderr != "" {
		t.Fatalf("current graph: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var decoded struct {
		Data        engine.RunSnapshot    `json:"data"`
		Diagnostics []workflow.Diagnostic `json:"diagnostics"`
	}
	if err := json.Unmarshal([]byte(stdout), &decoded); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"gitlab.retry.ignored", "plan.runner.no_match"} {
		found := false
		for _, diagnostic := range decoded.Diagnostics {
			found = found || diagnostic.Code == want
		}
		if !found {
			t.Fatalf("missing %s diagnostic: %s", want, stdout)
		}
	}
	id := strings.Repeat("a", 32)
	decoded.Data.ID = id
	decoded.Data.Result = &engine.RunResult{ID: id, Outcome: engine.OutcomeIncomplete, Diagnostics: decoded.Diagnostics}
	data, err := json.Marshal(decoded.Data)
	if err != nil {
		t.Fatal(err)
	}
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	_, publishErr := storage.Publish(store, storage.Record{
		Version: 1, Kind: "runs", ID: id, Created: now, Expires: now.Add(time.Hour),
	}, strings.NewReader(string(data)))
	closeErr := store.Close()
	if publishErr != nil || closeErr != nil {
		t.Fatalf("publish=%v close=%v", publishErr, closeErr)
	}
	for _, stored := range []bool{false, true} {
		for _, flag := range []string{"", "--verbose", "-v", "--warnings=all", "--format=json", "--format=jsonl"} {
			t.Run(fmt.Sprintf("stored=%t/flag=%s", stored, flag), func(t *testing.T) {
				args := []string{"graph"}
				if stored {
					args = append(args, id)
				} else {
					args = append(args, current...)
				}
				if flag != "" {
					args = append(args, flag)
				}
				code, stdout, stderr := logInvocation(t, dir, args...)
				if code != 0 {
					t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
				}
				if strings.HasPrefix(flag, "--format=") {
					var outcome struct {
						Diagnostics []workflow.Diagnostic `json:"diagnostics"`
					}
					if err := json.Unmarshal([]byte(stdout), &outcome); err != nil {
						t.Fatal(err)
					}
					if len(outcome.Diagnostics) != len(decoded.Diagnostics) || stderr != "" {
						t.Fatalf("structured diagnostics changed: stdout=%q stderr=%q", stdout, stderr)
					}
				} else {
					all := flag == "--verbose" || flag == "-v" || flag == "--warnings=all"
					if !strings.Contains(stderr, "gitlab.retry.ignored") ||
						strings.Contains(stderr, "scheduler_failure") != all ||
						!strings.Contains(stderr, "plan.runner.no_match") ||
						strings.Contains(stderr, "cli.graph.stored_flags") {
						t.Fatalf("unexpected diagnostic visibility: stdout=%q stderr=%q", stdout, stderr)
					}
				}
			})
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "user.yaml"), []byte("version: 1\ncommands: {graph: {verbose: true}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = logInvocation(t, dir, "graph", id)
	if code != 0 || !strings.Contains(stderr, "gitlab.retry.ignored") || strings.Contains(stderr, "cli.graph.stored_flags") {
		t.Fatalf("stored graph verbose default: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestDetachedStartReportsStoredFallbacks(t *testing.T) {
	store, err := storelocal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := strings.Repeat("a", 32)
	app := &application{}
	if ready, err := app.detachedRunStarted(store, id); err != nil || ready {
		t.Fatalf("unpublished run: ready=%v err=%v", ready, err)
	}
	snapshot := engine.RunSnapshot{Version: 1, ID: id, Plan: engine.PlanSnapshot{Jobs: []engine.JobSnapshot{
		{ID: "host", RunnerFallback: true},
		{ID: "bridge", Child: &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "child", RunnerFallback: true}}}},
		{ID: "configured"},
	}}}
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := storage.Publish(store, storage.Record{
		Version: 1, Kind: "runs", ID: id, Created: now, Expires: now.Add(time.Hour),
	}, strings.NewReader(string(data))); err != nil {
		t.Fatal(err)
	}
	ready, err := app.detachedRunStarted(store, id)
	if err != nil || !ready || len(app.outcome.Diagnostics) != 2 ||
		app.outcome.Diagnostics[0].JobID != "host" || app.outcome.Diagnostics[1].JobID != "child" ||
		app.outcome.Diagnostics[0].Code != "plan.runner.fallback" {
		t.Fatalf("detached fallback warnings: ready=%v diagnostics=%#v err=%v", ready, app.outcome.Diagnostics, err)
	}
}

func TestStoredGraphDoesNotDuplicateFallbackDiagnostics(t *testing.T) {
	dir := t.TempDir()
	store, err := storelocal.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("b", 32)
	snapshot := engine.RunSnapshot{
		Version: 1, ID: id,
		Plan: engine.PlanSnapshot{Jobs: []engine.JobSnapshot{
			{ID: "job", RunnerFallback: true},
			{ID: "bridge", Child: &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "job", RunnerFallback: true}}}},
		}},
		Result: &engine.RunResult{ID: id, Diagnostics: []workflow.Diagnostic{
			{Code: "plan.runner.fallback", JobID: "job", Severity: workflow.SeverityWarning, Message: "retained warning"},
		}},
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	_, publishErr := storage.Publish(store, storage.Record{
		Version: 1, Kind: "runs", ID: id, Created: now, Expires: now.Add(time.Hour),
	}, strings.NewReader(string(data)))
	if err := errors.Join(publishErr, store.Close()); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "graph", id, "--storage-root", filepath.Join(dir, "store"), "--format=json")
	var outcome struct {
		Diagnostics []workflow.Diagnostic `json:"diagnostics"`
	}
	if err := json.Unmarshal([]byte(stdout), &outcome); err != nil || code != 0 || stderr != "" || len(outcome.Diagnostics) != 2 {
		t.Fatalf("stored graph: code=%d diagnostics=%#v stderr=%s err=%v", code, outcome.Diagnostics, stderr, err)
	}
}

func TestGraphResolvesCurrentPlanWithoutRunningAndReplaysStoredRun(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nod.workflow.json")
	source := fmt.Sprintf(`{"version":1,"jobs":[
		{"id":"build","command":%s},
		{"id":"test","dependencies":[{"job":"build","condition":"success"}],"command":%s}
	]}`, testCommand(t, "output"), testCommand(t, "output"))
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "graph")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Waiting") ||
		!strings.Contains(stdout, "│") || strings.Contains(stdout, "tool-output") || strings.Contains(stdout, "Run ") {
		t.Fatalf("current graph: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "graph", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("current JSON graph: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var current struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &current); err != nil {
		t.Fatal(err)
	}
	if string(current.Data["id"]) != `""` {
		t.Fatalf("current graph ID missing or not empty: %s", stdout)
	}
	code, stdout, stderr = logInvocation(t, dir, "run", "--format", "json")
	if code != 0 {
		t.Fatalf("run: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var result struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{result.Data.ID[:2], result.Data.ID[:3], result.Data.ID} {
		code, stdout, stderr = logInvocation(t, dir, "graph", prefix)
		if code != 0 || stderr != "" || strings.Count(stdout, "Done") != 2 || !strings.Contains(stdout, "│") ||
			strings.Contains(stdout, "exit 0") || strings.Contains(stdout, "log:") {
			t.Fatalf("stored graph %s: code=%d stdout=%q stderr=%q", prefix, code, stdout, stderr)
		}
		for _, job := range result.Data.Jobs {
			last := job.Attempts[len(job.Attempts)-1]
			if !strings.Contains(stdout, " · id "+last.ID[:8]) {
				t.Errorf("stored graph omits job ID %s: %q", last.ID, stdout)
			}
		}
	}
	code, stdout, stderr = logInvocation(t, dir, "graph", result.Data.ID[:2], "--format", "json")
	if code != 0 {
		t.Fatalf("JSON graph: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var snapshot struct {
		Data engine.RunSnapshot `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Data.ID != result.Data.ID || snapshot.Data.Result == nil || len(snapshot.Data.Plan.Jobs) != 2 ||
		strings.Contains(stdout, `"command":{`) || strings.Contains(stdout, "NODRA_CLI_HELPER") ||
		strings.Contains(stdout, `"project":`) {
		t.Fatalf("invalid or sensitive stored graph: %s", stdout)
	}
	code, stdout, stderr = logInvocation(t, dir, "graph", result.Data.ID, "--file", "missing.json", "--env", "MODE=other")
	if code != 0 || !strings.Contains(stdout, "Done") ||
		!strings.Contains(stderr, "--env, --file do not affect a stored graph") {
		t.Fatalf("stored graph flags: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "graph", result.Data.ID, "--file", "missing.json", "--format", "json")
	doc := document(t, stdout, code)
	diagnostics, ok := doc["diagnostics"].([]any)
	if code != 0 || stderr != "" || !ok || len(diagnostics) != 1 ||
		!strings.Contains(stdout, "--file do not affect a stored graph") {
		t.Fatalf("stored graph JSON warning: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "graph", result.Data.ID, "--secret-provider", "invalid", "--format", "json")
	doc = document(t, stdout, code)
	if code != 0 || stderr != "" || doc["diagnostics"] == nil ||
		!strings.Contains(stdout, "--secret-provider do not affect a stored graph") {
		t.Fatalf("stored graph ignores workflow settings flags: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestCurrentGraphSnapshotIncludesGitLabStageGroups(t *testing.T) {
	dir := t.TempDir()
	config := `stages: ["Finish+Now", "build-First"]
later:
  stage: build-First
  script: echo later
earlier:
  stage: Finish+Now
  script: echo earlier
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := logInvocation(t, dir, "graph", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("current graph: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var snapshot struct {
		Data engine.RunSnapshot `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Data.Plan.Jobs) != 2 {
		t.Fatalf("current graph jobs = %#v", snapshot.Data.Plan.Jobs)
	}
	for _, want := range []engine.JobSnapshot{
		{ID: "later", Group: &workflow.Group{Name: "build-First", Order: 2}},
		{ID: "earlier", Group: &workflow.Group{Name: "Finish+Now", Order: 1}},
	} {
		var found *engine.JobSnapshot
		for i := range snapshot.Data.Plan.Jobs {
			if snapshot.Data.Plan.Jobs[i].ID == want.ID {
				found = &snapshot.Data.Plan.Jobs[i]
			}
		}
		if found == nil || found.Group == nil || *found.Group != *want.Group {
			t.Errorf("current graph group for %s = %#v, want %#v", want.ID, found, want.Group)
		}
	}
	code, stdout, stderr = logInvocation(t, dir, "graph", "--frontend", "gitlab", "--file", ".gitlab-ci.yml")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "○ Finish+Now  0/1 passed") ||
		!strings.Contains(stdout, "○ build-First  0/1 passed") ||
		strings.Index(stdout, "○ Finish+Now") > strings.Index(stdout, "○ build-First") ||
		!strings.Contains(stdout, "· needs earlier") || strings.Contains(stdout, "Enter to") {
		t.Fatalf("grouped graph: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json")
	if code != 0 {
		t.Fatalf("grouped run: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var result struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, ".gitlab-ci.yml")); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = logInvocation(t, dir, "graph", result.Data.ID)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "● Finish+Now  1/1 passed") ||
		!strings.Contains(stdout, "● build-First  1/1 passed") ||
		strings.Index(stdout, "● Finish+Now") > strings.Index(stdout, "● build-First") ||
		strings.Count(stdout, "Done") != 2 || !strings.Contains(stdout, "· needs earlier") {
		t.Fatalf("stored grouped graph: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestGitLabPlanSnapshotPreservesSafePoliciesWithoutResourceValues(t *testing.T) {
	dir := t.TempDir()
	config := `workflow:
  auto_cancel:
    on_new_commit: none
job:
  script: echo deploy
  when: manual
  manual_confirmation: Confirm the deployment
  retry: {max: 1, exit_codes: [17]}
  allow_failure: {exit_codes: [17]}
  resource_group: $RESOURCE
  interruptible: true
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "graph", "--frontend", "gitlab", "--file", ".gitlab-ci.yml",
		"--env", "RESOURCE=sensitive-resource-key", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("plan graph: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var snapshot struct {
		Data engine.RunSnapshot `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Data.Plan.Policies == nil || snapshot.Data.Plan.Policies.AutoCancel.OnNewCommit != workflow.AutoCancelNone ||
		len(snapshot.Data.Plan.Jobs) != 1 {
		t.Fatalf("snapshot policies = %#v", snapshot.Data.Plan)
	}
	job := snapshot.Data.Plan.Jobs[0]
	if job.ManualConfirmation != "Confirm the deployment" || job.Retries != 1 ||
		job.RetryPolicy == nil || job.RetryPolicy.ExitCodes[0] != 17 ||
		len(job.AllowFailureExitCodes) != 1 || job.AllowFailureExitCodes[0] != 17 || !job.Interruptible {
		t.Fatalf("snapshot job policy = %#v", job)
	}
	if strings.Contains(stdout, "sensitive-resource-key") || strings.Contains(stdout, `"resource_group"`) {
		t.Fatalf("snapshot persisted expanded resource key: %s", stdout)
	}
	code, stdout, stderr = logInvocation(t, dir, "graph", "--frontend", "gitlab", "--file", ".gitlab-ci.yml",
		"--env", "RESOURCE=sensitive-resource-key")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "confirmation: Confirm the deployment") {
		t.Fatalf("text graph omitted confirmation: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestGraphIDFailuresAndInteractiveLogRequireTerminal(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"graph", "a"},
		{"graph", "zz"},
		{"graph", "abcd"},
		{"log", "show", "ab", "--interactive"},
		{"log", "show", "ab", "--interactive", "--format", "json"},
	} {
		code, stdout, stderr := logInvocation(t, dir, args...)
		if code != 2 || stdout == "" && stderr == "" {
			t.Fatalf("%v: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}

func TestGraphShowsChildPipelineJobsAndIDs(t *testing.T) {
	dir := t.TempDir()
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"bridge","trigger":{"strategy":"mirror","workflow":{
		"version":1,"jobs":[{"id":"child-job","command":%s}]
	}}}]}`, testCommand(t, "output"))
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "graph")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "bridge") || !strings.Contains(stdout, "╰─ ○ child-job  Waiting") {
		t.Fatalf("current graph omits child pipeline: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "run", "--format", "json")
	if code != 0 {
		t.Fatalf("run: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var result struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data.Children) != 1 || len(result.Data.Children[0].Jobs) != 1 {
		t.Fatalf("missing child result: %s", stdout)
	}
	child := result.Data.Children[0]
	attempt := child.Jobs[0].Attempts[0].ID
	code, stdout, stderr = logInvocation(t, dir, "graph", result.Data.ID)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "child run "+child.ID[:8]) ||
		!strings.Contains(stdout, "╰─ ● child-job  Done") || !strings.Contains(stdout, " · id "+attempt[:8]) {
		t.Fatalf("stored graph omits child pipeline IDs: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "log", "show", attempt[:8])
	if code != 0 || !strings.Contains(stdout, "tool-output") {
		t.Fatalf("child attempt ID from graph is not usable: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}
