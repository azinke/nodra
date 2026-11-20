package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/cli/logs"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
)

func logInvocation(t *testing.T, dir string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), append([]string{"--storage-root", filepath.Join(dir, "state")}, args...), Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	return code, stdout.String(), stderr.String()
}

func expireStoredRecord(t *testing.T, root string, record storage.Record, expiry time.Time) {
	t.Helper()
	record.Expires = expiry
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "store", "records", record.Kind, record.ID+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRunPersistsDistinctAttemptIDsAndReplaysLogs(t *testing.T) {
	dir := t.TempDir()
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"build","retries":1,"command":%s}]}`, testCommand(t, "output-failure"))
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "run", "--format", "json")
	if code != 1 {
		t.Fatalf("run: %d %q %q", code, stdout, stderr)
	}
	var outcome struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &outcome); err != nil {
		t.Fatal(err)
	}
	attempts := outcome.Data.Jobs[0].Attempts
	if len(attempts) != 2 || len(attempts[0].ID) != 64 || attempts[0].ID == attempts[1].ID {
		t.Fatalf("attempt IDs: %#v", attempts)
	}
	for _, attempt := range attempts {
		code, stdout, stderr := logInvocation(t, dir, "log", "show", attempt.ID[:8])
		if code != 0 || stdout != "attempt-output\n" || stderr != "" {
			t.Fatalf("text replay: %d %q %q", code, stdout, stderr)
		}
		code, stdout, stderr = logInvocation(t, dir, "log", "show", attempt.ID, "--format", "json")
		document(t, stdout, code)
		var replay struct {
			Data struct {
				Record  storage.Record `json:"record"`
				Content string         `json:"content"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(stdout), &replay); err != nil {
			t.Fatal(err)
		}
		var metadata logs.Metadata
		if err := json.Unmarshal(replay.Data.Record.Metadata, &metadata); err != nil {
			t.Fatal(err)
		}
		retained := replay.Data.Record.Expires.Sub(replay.Data.Record.Created)
		if code != 0 || replay.Data.Content != "attempt-output\n" || metadata.Attempt != attempt.Number ||
			retained < logs.Retention || retained > logs.Retention+time.Minute {
			t.Fatalf("JSON replay: %d %q %q", code, stdout, stderr)
		}
	}
	blobs, err := filepath.Glob(filepath.Join(dir, "state", "store", "blobs", "*", "*"))
	if err != nil || len(blobs) != 3 {
		t.Fatalf("expected one deduplicated log blob, one run snapshot, and one retry key: %v %v", blobs, err)
	}
}

func TestLogShowReportsMissingInvalidAndExpiredLogs(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"abcdef01", "../outside", "abc"} {
		code, stdout, _ := logInvocation(t, dir, "log", "show", id, "--format", "json")
		if code != 2 {
			t.Fatalf("invalid/missing ID %q: %d %s", id, code, stdout)
		}
		document(t, stdout, code)
	}
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	record, err := storage.Publish(store, storage.Record{
		Version: 1, Kind: "logs", ID: id,
		Created: time.Now().Add(-31 * 24 * time.Hour), Expires: time.Now().Add(time.Hour),
	}, strings.NewReader("expired"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	expireStoredRecord(t, filepath.Join(dir, "state"), record, time.Now().Add(-time.Hour))
	code, stdout, _ := logInvocation(t, dir, "log", "show", id[:8], "--format", "json")
	if code != 2 {
		t.Fatalf("expired log available: %d %s", code, stdout)
	}
	blobs, err := filepath.Glob(filepath.Join(dir, "state", "store", "blobs", "*", "*"))
	if err != nil || len(blobs) != 0 {
		t.Fatalf("automatic expiration did not reclaim content: %v %v", blobs, err)
	}
}

func TestLogShowAcceptsTwoCharactersAndRequiresMoreOnlyOnAmbiguity(t *testing.T) {
	dir := t.TempDir()
	publish := func(id, text string) {
		t.Helper()
		store, err := storelocal.Open(filepath.Join(dir, "state"))
		if err != nil {
			t.Fatal(err)
		}
		_, publishErr := storage.Publish(store, storage.Record{
			Version: 1, Kind: "logs", ID: id, Created: time.Now(), Expires: time.Now().Add(logs.Retention),
		}, strings.NewReader(text))
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		if publishErr != nil {
			t.Fatal(publishErr)
		}
	}
	first, second := "aaa"+strings.Repeat("0", 61), "aab"+strings.Repeat("0", 61)
	publish(first, "first\n")
	code, stdout, stderr := logInvocation(t, dir, "log", "show", "aa")
	if code != 0 || stdout != "first\n" || stderr != "" {
		t.Fatalf("unique two-character prefix: %d %q %q", code, stdout, stderr)
	}
	publish(second, "second\n")
	code, stdout, stderr = logInvocation(t, dir, "log", "show", "aa")
	if code != 2 || stdout != "" || !strings.Contains(stderr, first) || !strings.Contains(stderr, second) {
		t.Fatalf("ambiguous prefix: %d %q %q", code, stdout, stderr)
	}
	for prefix, expected := range map[string]string{"aaa": "first\n", "aab": "second\n"} {
		code, stdout, stderr = logInvocation(t, dir, "log", "show", prefix)
		if code != 0 || stdout != expected || stderr != "" {
			t.Fatalf("unique three-character prefix: %d %q %q", code, stdout, stderr)
		}
	}
}

func TestLogPersistenceFailurePreventsExecution(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(testSource(t, "output")), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "state"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state", "store"), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "run", "--format", "json")
	if code != 3 || strings.Contains(stderr, "tool-output") {
		t.Fatalf("failed persistence did not stop execution: %d %s %s", code, stdout, stderr)
	}
	document(t, stdout, code)
}
