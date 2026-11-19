package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/cli/logs"
	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
)

func TestRunsListsStoredSnapshots(t *testing.T) {
	dir := t.TempDir()
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	publish := func(id string, created time.Time, result *engine.RunResult) {
		t.Helper()
		data, err := json.Marshal(engine.RunSnapshot{Version: 1, ID: id, Result: result})
		if err != nil {
			t.Fatal(err)
		}
		expiry := created.Add(30 * 24 * time.Hour)
		record, err := storage.Publish(store, storage.Record{
			Version: 1, Kind: "runs", ID: id, Created: created, Expires: now.Add(30 * 24 * time.Hour),
		}, strings.NewReader(string(data)))
		if err != nil {
			t.Fatal(err)
		}
		if !expiry.After(now) {
			expireStoredRecord(t, filepath.Join(dir, "state"), record, expiry)
		}
	}
	old := strings.Repeat("a", 32)
	newer := strings.Repeat("b", 32)
	expired := strings.Repeat("c", 32)
	publish(old, now.Add(-time.Hour), &engine.RunResult{ID: old, Outcome: engine.OutcomeFailed})
	publish(newer, now.Add(-time.Minute), nil)
	publish(expired, now.Add(-31*24*time.Hour), nil)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "runs", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"data":[]`) {
		t.Fatalf("default runs should omit legacy snapshots without a project scope: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "runs")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Use --all") || strings.Contains(stdout, old) {
		t.Fatalf("hidden history hint: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "runs", "--all", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("runs: %d %q %q", code, stdout, stderr)
	}
	var result struct {
		Data []runSummary `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data) != 2 || result.Data[0].ID != newer || result.Data[0].Status != "incomplete" ||
		result.Data[1].ID != old || result.Data[1].Status != "failed" {
		t.Fatalf("runs = %#v", result.Data)
	}
	code, stdout, stderr = logInvocation(t, dir, "runs", "--all")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "RUN ID") ||
		!strings.Contains(stdout, newer) || !strings.Contains(stdout, "failed") ||
		strings.Contains(stdout, expired) || strings.Contains(stdout, "Use --all") ||
		strings.Index(stdout, newer) > strings.Index(stdout, old) {
		t.Fatalf("text runs: %d %q %q", code, stdout, stderr)
	}
}

func TestRunStillAcceptsListJobNames(t *testing.T) {
	dir := t.TempDir()
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"ls","command":%s},{"id":"list","command":%s}]}`,
		testCommand(t, "output"), testCommand(t, "output"))
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	for _, job := range []string{"ls", "list"} {
		code, stdout, stderr := logInvocation(t, dir, "run", job, "--format", "json")
		if code != 0 {
			t.Fatalf("run %s: %d %q %q", job, code, stdout, stderr)
		}
		var result struct {
			Data engine.RunResult `json:"data"`
		}
		if err := json.Unmarshal([]byte(stdout), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Data.Jobs) != 1 || result.Data.Jobs[0].JobID != job {
			t.Fatalf("run %s selected %#v", job, result.Data.Jobs)
		}
	}
}

func TestRunsEmptyAndCorruptSnapshot(t *testing.T) {
	dir := t.TempDir()
	code, stdout, stderr := logInvocation(t, dir, "runs", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"data":[]`) {
		t.Fatalf("empty runs: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "runs")
	if code != 0 || stderr != "" || strings.Contains(stdout, "Use --all") {
		t.Fatalf("empty runs should not suggest hidden history: %d %q %q", code, stdout, stderr)
	}
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = storage.Publish(store, storage.Record{
		Version: 1, Kind: "runs", ID: strings.Repeat("a", 32), Created: time.Now(),
	}, strings.NewReader("invalid json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = logInvocation(t, dir, "runs", "--all", "--format", "json")
	if code != 3 || !strings.Contains(stdout, "decode stored run") {
		t.Fatalf("corrupt run: %d %q %q", code, stdout, stderr)
	}
}

func TestRunsMatchSymlinkedProjectsAndUnavailablePaths(t *testing.T) {
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	alias := filepath.Join(dir, "alias")
	other := filepath.Join(dir, "other")
	for _, path := range []string{project, other} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(project, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32), strings.Repeat("d", 32)}
	paths := []string{project, alias, other, filepath.Join(dir, "removed")}
	for i, path := range paths {
		snapshot := engine.RunSnapshot{
			Version: 1, ID: ids[i], Project: path,
			Scope: storeScope(settings.Settings{Workspace: path}),
		}
		data, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		metadata, err := json.Marshal(logs.RunRecordMetadata{
			Project: path, Scope: storeScope(settings.Settings{Workspace: path}),
		})
		if err != nil {
			t.Fatal(err)
		}
		content := string(data)
		if path == other {
			content = "invalid json"
		}
		if _, err := storage.Publish(store, storage.Record{
			Version: 1, Kind: "runs", ID: ids[i], Created: time.Now(), Metadata: metadata,
		}, strings.NewReader(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, workspace := range []string{project, alias} {
		code, stdout, stderr := logInvocation(t, dir, "runs", "--workspace", workspace, "--format", "json")
		if code != 0 || stderr != "" {
			t.Fatalf("runs for %s: %d %q %q", workspace, code, stdout, stderr)
		}
		var result struct {
			Data []runSummary `json:"data"`
		}
		if err := json.Unmarshal([]byte(stdout), &result); err != nil {
			t.Fatal(err)
		}
		got := make(map[string]bool)
		for _, run := range result.Data {
			got[run.ID] = true
		}
		if len(result.Data) != 2 || !got[ids[0]] || !got[ids[1]] {
			t.Fatalf("runs for %s: %#v", workspace, result.Data)
		}
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "runs", "--workspace", project, "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, ids[0]) || strings.Contains(stdout, ids[1]) {
		t.Fatalf("runs with removed alias: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "runs", "--all", "--workspace", project, "--format", "json")
	if code != 3 || !strings.Contains(stdout, "decode stored run") {
		t.Fatalf("all runs should read foreign snapshots: %d %q %q", code, stdout, stderr)
	}
}

func TestRunsFilterByProjectAndShowNameAndProject(t *testing.T) {
	dir := t.TempDir()
	firstProject := filepath.Join(dir, "first")
	secondProject := filepath.Join(dir, "second")
	for _, project := range []string{firstProject, secondProject} {
		if err := os.MkdirAll(project, 0700); err != nil {
			t.Fatal(err)
		}
	}
	source := fmt.Sprintf(`{"version":1,"name":"Release\tDeploy\n\u001b[31m","jobs":[{"id":"job","command":%s}]}`, testCommand(t, "output"))
	if err := os.WriteFile(filepath.Join(firstProject, "nod.workflow.json"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secondProject, "nod.workflow.json"),
		[]byte(fmt.Sprintf(`{"version":1,"jobs":[{"id":"job","command":%s}]}`, testCommand(t, "output"))), 0600); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{firstProject, secondProject} {
		code, stdout, stderr := logInvocation(t, dir, "run", "--workspace", project, "--format", "json")
		if code != 0 {
			t.Fatalf("run in %s: %d %q %q", project, code, stdout, stderr)
		}
	}

	code, stdout, stderr := logInvocation(t, dir, "runs", "--workspace", firstProject, "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("project runs: %d %q %q", code, stdout, stderr)
	}
	var result struct {
		Data []runSummary `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data) != 1 || result.Data[0].Project != firstProject ||
		result.Data[0].Name != "Release\tDeploy\n\u001b[31m" {
		t.Fatalf("project runs = %#v", result.Data)
	}

	code, stdout, stderr = logInvocation(t, dir, "runs", "--all", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("all runs: %d %q %q", code, stdout, stderr)
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data) != 2 {
		t.Fatalf("all runs = %#v", result.Data)
	}
	names := map[string]bool{}
	projects := map[string]bool{}
	for _, run := range result.Data {
		names[run.Name] = true
		projects[run.Project] = true
	}
	if !names["Release\tDeploy\n\u001b[31m"] || !names["nod.workflow.json"] ||
		!projects[firstProject] || !projects[secondProject] {
		t.Fatalf("all runs metadata: names=%#v projects=%#v", names, projects)
	}

	code, stdout, stderr = logInvocation(t, dir, "runs", "--workspace", firstProject)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "NAME") || !strings.Contains(stdout, "PROJECT") ||
		!strings.Contains(stdout, "Release Deploy") || strings.Contains(stdout, "\x1b") ||
		strings.Contains(stdout, "Release\t") || !strings.Contains(stdout, displayProject(firstProject)) {
		t.Fatalf("text runs: %d %q %q", code, stdout, stderr)
	}
}
