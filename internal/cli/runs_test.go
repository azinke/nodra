package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	code, stdout, stderr = logInvocation(t, dir, "runs")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "RUN ID") ||
		!strings.Contains(stdout, newer) || !strings.Contains(stdout, "failed") ||
		strings.Contains(stdout, expired) || strings.Index(stdout, newer) > strings.Index(stdout, old) {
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
	code, stdout, stderr = logInvocation(t, dir, "runs", "--format", "json")
	if code != 3 || !strings.Contains(stdout, "decode stored run") {
		t.Fatalf("corrupt run: %d %q %q", code, stdout, stderr)
	}
}
