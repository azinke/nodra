package ui

import (
	"bytes"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/runnerpool"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func renderResult(t *testing.T, format string, data any) string {
	t.Helper()
	var stdout bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Format: format})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reporter.Close() })
	if err := reporter.Finish(Outcome{Version: 1, Command: "test", Data: data}); err != nil {
		t.Fatal(err)
	}
	return stdout.String()
}

func TestCommandResultsTextAndJSONCompatibility(t *testing.T) {
	emptySources := []engine.Source{}
	emptyJobs := []PlannedJob{}
	emptySecrets := []SecretIdentifier{}
	emptyLeases := []runnerpool.Record{}
	var zero any = 0
	var falseValue any = false
	var emptyValue any = ""
	cases := []struct {
		name string
		data any
		json string
		text string
	}{
		{"validate", ValidationResult{Valid: true, Jobs: 0}, `{"valid":true,"jobs":0,"sources":null}`, "Valid: true\nJobs: 0\nSources: none\n"},
		{"validate-empty-sources", ValidationResult{Valid: true, Sources: emptySources}, `{"valid":true,"jobs":0,"sources":[]}`, "Sources: none"},
		{"plan", PlanResult{Jobs: emptyJobs}, `{"jobs":[],"sources":null}`, "No planned jobs"},
		{"plan-null-jobs", PlanResult{Sources: emptySources}, `{"jobs":null,"sources":[]}`, "No planned jobs"},
		{"plan-names", PlanNamesResult{Jobs: []PlannedJobName{{Name: "build", Stage: "compile"}}}, `{"jobs":[{"name":"build","stage":"compile"}]}`, "JOB"},
		{"config-set", ConfigSet{Key: "concurrency", Value: "4", Updated: "user", Effective: true}, `{"key":"concurrency","value":"4","updated":"user","effective":true}`, "Updated user setting concurrency: 4\nEffective: true\n"},
		{"config-set-zero", ConfigSet{Key: "concurrency", Value: "4", Updated: "user", EffectiveValue: &zero}, `{"key":"concurrency","value":"4","updated":"user","effective":false,"effective_value":0}`, "Effective value: 0"},
		{"config-set-false", ConfigSet{Key: "quiet", Value: "true", Updated: "user", EffectiveValue: &falseValue}, `{"key":"quiet","value":"true","updated":"user","effective":false,"effective_value":false}`, "Effective value: false"},
		{"config-set-empty", ConfigSet{Key: "scratch_root", Value: "path", Updated: "user", EffectiveValue: &emptyValue}, `{"key":"scratch_root","value":"path","updated":"user","effective":false,"effective_value":""}`, "Effective value: \n"},
		{"config-remove", ConfigRemoved{Key: "concurrency", Removed: true}, `{"key":"concurrency","removed":true}`, "Removed user setting concurrency\n"},
		{"config-remove-not-found", ConfigRemoved{Key: "concurrency"}, `{"key":"concurrency","removed":false}`, "User setting concurrency not found\n"},
		{"secret-stored", SecretStored{Scope: "default", Name: "TOKEN", Stored: true}, `{"scope":"default","name":"TOKEN","stored":true}`, "Stored secret default/TOKEN\n"},
		{"secret-set-canceled", SecretStored{Scope: "default", Name: "TOKEN"}, `{"scope":"default","name":"TOKEN","stored":false}`, "Canceled storing secret default/TOKEN\n"},
		{"secret-list", SecretList{Scope: "default", Secrets: emptySecrets}, `{"scope":"default","secrets":[]}`, "No inventoried secrets"},
		{"secret-list-null", SecretList{Scope: "default"}, `{"scope":"default","secrets":null}`, "No inventoried secrets"},
		{"secret-removed", SecretRemoved{Scope: "default", Name: "TOKEN", Removed: true}, `{"scope":"default","name":"TOKEN","removed":true}`, "Removed secret default/TOKEN\n"},
		{"secret-remove-canceled", SecretRemoved{Scope: "default", Name: "TOKEN"}, `{"scope":"default","name":"TOKEN","removed":false}`, "Canceled removing secret default/TOKEN\n"},
		{"secret-not-found", SecretRemoved{Scope: "default", Name: "TOKEN", Removed: true, NotFound: true}, `{"scope":"default","name":"TOKEN","removed":true}`, "Secret default/TOKEN not found; inventory updated\n"},
		{"leases", RunnerLeases{Leases: emptyLeases}, `{"leases":[]}`, "No runner leases\n"},
		{"leases-null", RunnerLeases{}, `{"leases":null}`, "No runner leases\n"},
		{"recover", RunnerRecovered{Recovered: "lease"}, `{"recovered":"lease"}`, "Recovered runner lease lease\n"},
		{"cache-removed", CacheRemoved{Key: "build", Removed: true}, `{"key":"build","removed":true}`, "Removed cache build\n"},
		{"cache-not-found", CacheRemoved{Key: "build"}, `{"key":"build","removed":false}`, "Cache build not found\n"},
		{"cache-canceled", CacheRemoved{Key: "build", Canceled: true}, `{"key":"build","removed":false}`, "Canceled removing cache build\n"},
		{"workspace", WorkspacePrune{}, `{"removed_runs":null,"kept_workspaces":0}`, "No workspace runs removed\nKept workspaces: 0\n"},
		{"workspace-empty", WorkspacePrune{RemovedRuns: []string{}, KeptWorkspaces: 2}, `{"removed_runs":[],"kept_workspaces":2}`, "Kept workspaces: 2"},
		{"version", VersionResult{ApplicationVersion: "development", SchemaVersion: 1}, `{"application_version":"development","schema_version":1}`, "nod development\nSchema version: 1\n"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			text := renderResult(t, "text", test.data)
			if !strings.Contains(text, test.text) || json.Valid([]byte(text)) {
				t.Fatalf("text = %q, want human-readable output containing %q", text, test.text)
			}
			assertResultJSON(t, test.data, test.json)
			assertSortedTopLevelKeys(t, test.data)
		})
	}
}

func TestPlanNamesTextShowsStagesAndMissingStage(t *testing.T) {
	text := renderResult(t, "text", PlanNamesResult{Jobs: []PlannedJobName{
		{Name: "build", Stage: "compile"},
		{Name: "manual"},
	}})
	for _, want := range []string{"JOB", "STAGE", "build", "compile", "manual", "-"} {
		if !strings.Contains(text, want) {
			t.Errorf("names output missing %q: %s", want, text)
		}
	}
	if strings.Contains(text, "Backend") || strings.Contains(text, "Sources") {
		t.Fatalf("names output contains full plan details: %s", text)
	}
}

// assertSortedTopLevelKeys keeps JSON byte-compatible with the map-based
// results these types replaced, which encoding/json emitted in key order.
func assertSortedTopLevelKeys(t *testing.T, data any) {
	t.Helper()
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	if _, err := decoder.Token(); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key.(string))
		var skip json.RawMessage
		if err := decoder.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	if !sort.StringsAreSorted(keys) {
		t.Fatalf("JSON keys %v are not sorted: %s", keys, encoded)
	}
}

func assertResultJSON(t *testing.T, data any, expected string) {
	t.Helper()
	output := renderResult(t, "json", data)
	var envelope struct {
		Version int             `json:"version"`
		Command string          `json:"command"`
		Exit    int             `json:"exit_code"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Version != 1 || envelope.Command != "test" || envelope.Exit != 0 || strings.Count(output, "\n") != 1 {
		t.Fatalf("unexpected JSON envelope: %s", output)
	}
	var got, want any
	if err := json.Unmarshal(envelope.Data, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("JSON data = %s, want %s", envelope.Data, expected)
	}
}

func TestConfigTextOriginsSafeSortedMapsAndJSON(t *testing.T) {
	content := ConfigShow{Settings: settings.Settings{
		Version: 1, Concurrency: 3, GracePeriod: 2 * time.Second,
		Workspace: "\x1b[31mworkspace\x1b[0m\nfolder", Environment: map[string]string{"z": "last", "a\tkey": "first\x07"},
		SecretEnv: map[string]string{"TOKEN": "ENV_TOKEN"}, SecretGrants: map[string]string{"TOKEN": "default/token"},
	}}
	text := renderResult(t, "text", content)
	for _, want := range []string{"workspace: workspace folder", "concurrency: 3", "grace_period: 2s", "a key: first", "TOKEN: ENV_TOKEN", "TOKEN: default/token", "scratch_root:", "offline: false"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	if strings.ContainsAny(text, "\x1b\x07\t") || strings.Contains(text, "origin:") || strings.Index(text, "a key: first") > strings.Index(text, "z: last") {
		t.Fatalf("unsafe, unsorted or unexpected origins: %q", text)
	}
	settingsJSON, err := json.Marshal(content.Settings)
	if err != nil {
		t.Fatal(err)
	}
	assertResultJSON(t, content, `{"settings":`+string(settingsJSON)+`}`)
	sources := map[string]string{"concurrency": "user\x1b[0m", "workspace": "project"}
	content.Sources = &sources
	text = renderResult(t, "text", content)
	if !strings.Contains(text, "concurrency: 3 (origin: user)") || strings.Contains(text, "\x1b") {
		t.Fatalf("unsafe or missing origins: %q", text)
	}
	sourcesJSON, err := json.Marshal(sources)
	if err != nil {
		t.Fatal(err)
	}
	assertResultJSON(t, content, `{"settings":`+string(settingsJSON)+`,"sources":`+string(sourcesJSON)+`}`)
	var nilSources map[string]string
	content.Sources = &nilSources
	assertResultJSON(t, content, `{"settings":`+string(settingsJSON)+`,"sources":null}`)
}

func TestPlanTextIncludesNestedSettingsAndPreservesJSON(t *testing.T) {
	child, err := workflow.NewWithName([]workflow.Job{{ID: "child", Action: workflow.Command{Path: "echo", Args: []string{"child message"}}}}, "child workflow")
	if err != nil {
		t.Fatal(err)
	}
	expand := false
	job := workflow.Job{
		ID: "build", Description: "Compile\x1b[31m safely\x1b[0m", SkipReason: "never runs", Group: &workflow.Group{Name: "stage", Order: 2},
		Tags: []string{"linux"}, Requirements: []string{"network"},
		Action: workflow.Command{Path: "sh", Args: []string{"-c", "echo hello\nworld", "column\tvalue", "\x1b[31mred"}, Dir: "src",
			Env: map[string]string{"Z": "last", "A": "first"}, Timeout: time.Minute, Image: "builder", ImageEntrypoint: []string{"sh"}},
		Steps:        []workflow.Step{{Name: "check", Command: workflow.Command{Path: "test"}}},
		Dependencies: []workflow.Dependency{{JobID: "prepare", Condition: workflow.Always, Optional: true, AnyOf: true}},
		AllowFailure: true, AllowFailureExitCodes: []int{7}, Manual: true, ManualConfirmation: "continue?",
		Retries: 2, RetryPolicy: &workflow.RetryPolicy{When: []workflow.FailureKind{workflow.FailureScript}, ExitCodes: []int{8}},
		Delay: time.Second, ResourceGroup: "lock", Interruptible: true, Secrets: map[string]string{"token": "TOKEN"},
		Coverage: "coverage regex", Environment: &workflow.Environment{Name: "production", URL: "https://example.invalid", AutoStopIn: time.Hour, DeploymentTier: "production"},
		Pages:     &workflow.Pages{Publish: "public", PathPrefix: "preview", ExpireIn: time.Hour},
		Hooks:     &workflow.Hooks{PreGetSources: []workflow.Command{{Path: "hook"}}},
		Artifacts: &workflow.ArtifactSpec{Paths: []string{"out"}, Exclude: []string{"private"}, Producers: []string{"prepare"}, Upstream: []workflow.UpstreamProducer{{RunID: "parent", JobID: "producer", Optional: true}}},
		Caches:    []workflow.CacheSpec{{Key: "cache", FallbackKeys: []string{"fallback"}, Paths: []string{"cached"}, Policy: workflow.CachePull}},
		Services:  []workflow.Service{{Image: "database", Aliases: []string{"db"}, Variables: map[string]string{"MODE": "test"}}},
		Trigger:   &workflow.Trigger{Strategy: "depend", RunID: "child-run", Workflow: &child},
	}
	content := PlanResult{
		Name: "pipeline", Jobs: []PlannedJob{{Job: job, Backend: "local", Runner: "runner", Status: engine.StatusBlocked, BlockedReason: "no capacity", Executor: "shell", Pool: "pool"}},
		Sources:   []engine.Source{{Identity: "workflow.json", Digest: "digest"}},
		Variables: []workflow.VariableDefinition{{Name: "MODE", Description: "mode description", Options: []string{"dev", "prod"}, Expand: &expand}},
	}
	text := renderResult(t, "text", content)
	for _, want := range []string{
		"Workflow: pipeline", "workflow.json (digest: digest)", "Variable: MODE", "Expand: false", "prod",
		"Job: build", "Backend: local", "Runner: runner", "Executor: shell", "Pool: pool", "Blocked reason: no capacity",
		"Description: Compile safely", "Skip reason: never runs", "Group: stage", "Group order: 2", "linux", "network", "Command: sh",
		`"echo hello\nworld"`, `"column\tvalue"`, `"\x1b[31mred"`, "Directory: src", "A: first", "Z: last", "Timeout: 1m0s", "Image: builder", "Image entrypoint:",
		"Name: check", "Job: prepare", "Condition: always", "Optional: true", "Any of: true", "Allow failure: true",
		"Allowed failure exit codes:", "Manual: true", "Manual confirmation: continue?", "Retries: 2", "script_failure",
		"Retry exit codes:", "Delay: 1s", "Resource group: lock", "Interruptible: true", "token: TOKEN",
		"Coverage: coverage regex", "Environment: production", "Deployment tier: production", "Auto stop in: 1h0m0s", "Pages publish: public",
		"Pages path prefix: preview", "Pages expire in: 1h0m0s", "Command: hook", "Artifacts:", "private",
		"Upstream run: parent", "Upstream job: producer", "Cache: cache", "fallback", "Policy: pull",
		"Service: database", "db", "MODE: test", "Strategy: depend", "Run: child-run", "Workflow: child workflow", "Job: child",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("plan text missing %q", want)
		}
	}
	if strings.ContainsAny(text, "\x1b\t") || strings.Index(text, "A: first") > strings.Index(text, "Z: last") {
		t.Fatalf("unsafe or unsorted plan output: %q", text)
	}
	oldResult := map[string]any{"name": content.Name, "jobs": content.Jobs, "sources": content.Sources, "variables": content.Variables}
	expected, err := json.Marshal(oldResult)
	if err != nil {
		t.Fatal(err)
	}
	assertResultJSON(t, content, string(expected))
}

func TestResultLongValuesDoNotAmplifyFollowingFields(t *testing.T) {
	long := strings.Repeat("界", 10000)
	content := ConfigShow{Settings: settings.Settings{Workspace: long, Environment: map[string]string{long: long}}}
	text := renderResult(t, "text", content)
	if strings.Count(text, long) != 3 || len(text) > 3*len(long)+2000 || !strings.Contains(text, "\n  concurrency: 0\n") {
		t.Fatalf("long fields were truncated, amplified or padded (bytes=%d)", len(text))
	}
	plan := PlanResult{Jobs: []PlannedJob{{Job: workflow.Job{ID: long}}, {Job: workflow.Job{ID: "short"}}}}
	text = renderResult(t, "text", plan)
	if len(text) > len(long)+1000 || !strings.Contains(text, "\nJob: short\n") {
		t.Fatalf("long job padded later output (bytes=%d)", len(text))
	}
}

func TestLeaseAndInventoryTextPreserveOrderAndCleanControls(t *testing.T) {
	leases := RunnerLeases{Leases: []runnerpool.Record{
		{
			ID: "second", Runner: "runner\x1b[31m\x1b[0m", Concurrency: 2, Pool: "pool",
			RunID: "run", JobID: "job\nname", Attempt: 3, Active: true,
			Capacity:    runnerpool.Budget{CPU: 4000, Memory: 8000},
			Reservation: runnerpool.Budget{CPU: 1000, Memory: 2000}, Exclusive: []string{"device\tname"},
		},
		{ID: "first"},
	}}
	text := renderResult(t, "text", leases)
	for _, want := range []string{
		"Runner: runner", "Concurrency: 2", "Pool: pool", "Run: run", "Job: job name", "Attempt: 3", "Active: true",
		"Capacity CPU (millicores): 4000", "Capacity memory (bytes): 8000",
		"Reserved CPU (millicores): 1000", "Reserved memory (bytes): 2000", "device name",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	if strings.ContainsAny(text, "\x1b\t") || strings.Index(text, "Lease: second") > strings.Index(text, "Lease: first") {
		t.Fatalf("unsafe or reordered leases: %q", text)
	}
	expected, err := json.Marshal(map[string]any{"leases": leases.Leases})
	if err != nil {
		t.Fatal(err)
	}
	assertResultJSON(t, leases, string(expected))
	inventory := SecretList{Scope: "scope\nname", Secrets: []SecretIdentifier{{Name: "z\x07"}, {Name: "a"}}}
	if got, want := renderResult(t, "text", inventory), "Scope: scope name\n  - z\n  - a\n"; got != want {
		t.Fatalf("inventory = %q, want %q", got, want)
	}
	prune := WorkspacePrune{RemovedRuns: []string{"second\x1b[0m", "first"}, KeptWorkspaces: 1}
	if got, want := renderResult(t, "text", prune), "Removed runs:\n  - second\n  - first\nKept workspaces: 1\n"; got != want {
		t.Fatalf("prune = %q, want %q", got, want)
	}
}

func TestTextRejectsUnsupportedDataAndAllowsRawStrings(t *testing.T) {
	if got := renderResult(t, "text", "plain text\n"); got != "plain text\n" {
		t.Fatalf("raw string = %q", got)
	}
	var stdout bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	err = reporter.Finish(Outcome{Data: map[string]any{"unexpected": true}})
	if err == nil || !strings.Contains(err.Error(), "unsupported text result type") || stdout.Len() != 0 {
		t.Fatalf("unsupported result err=%v output=%q", err, stdout.String())
	}
}
