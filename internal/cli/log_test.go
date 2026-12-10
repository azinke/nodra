package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
		if code != 0 || !strings.HasPrefix(stdout, "$ ") || !strings.HasSuffix(stdout, "\nattempt-output\n") || stderr != "" {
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
		if code != 0 || !strings.HasPrefix(replay.Data.Content, "$ ") || !strings.HasSuffix(replay.Data.Content, "\nattempt-output\n") || metadata.Attempt != attempt.Number ||
			retained < logs.Retention || retained > logs.Retention+time.Minute {
			t.Fatalf("JSON replay: %d %q %q", code, stdout, stderr)
		}
	}
	code, stdout, stderr = logInvocation(t, dir, "storage", "prune")
	if code != 0 {
		t.Fatalf("prune: %d %q %q", code, stdout, stderr)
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
	for _, prefix := range []string{id[:8], id} {
		code, stdout, _ := logInvocation(t, dir, "log", "show", prefix, "--format", "json")
		if code != 2 {
			t.Fatalf("expired log available: %d %s", code, stdout)
		}
	}
	blobs, err := filepath.Glob(filepath.Join(dir, "state", "store", "blobs", "*", "*"))
	if err != nil || len(blobs) != 1 {
		t.Fatalf("log show should not reclaim content: %v %v", blobs, err)
	}
	code, stdout, _ := logInvocation(t, dir, "storage", "prune", "--kind", "log", "--format", "json")
	if code != 0 {
		t.Fatalf("prune: %d %s", code, stdout)
	}
	blobs, err = filepath.Glob(filepath.Join(dir, "state", "store", "blobs", "*", "*"))
	if err != nil || len(blobs) != 0 {
		t.Fatalf("explicit prune did not reclaim content: %v %v", blobs, err)
	}
}

func TestLogShowDoesNotScanUnrelatedRecords(t *testing.T) {
	dir := t.TempDir()
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	record, err := storage.Publish(store, testLogRecord(), strings.NewReader("retained\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "state", "store", "records")
	if err := os.Mkdir(filepath.Join(root, "artifacts"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"logs", "artifacts"} {
		if err := os.WriteFile(filepath.Join(root, kind, strings.Repeat("b", 64)+".json"), []byte("corrupt"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, prefix := range []string{record.ID[:2], record.ID[:8], record.ID} {
		code, stdout, stderr := logInvocation(t, dir, "log", "show", prefix)
		if code != 0 || stdout != "retained\n" || stderr != "" {
			t.Fatalf("lookup %q scanned unrelated records: %d %q %q", prefix, code, stdout, stderr)
		}
	}
}

func testLogRecord() storage.Record {
	return storage.Record{
		Version: 1, Kind: "logs", ID: strings.Repeat("a", 64),
		Created: time.Now(), Expires: time.Now().Add(logs.Retention),
	}
}

func BenchmarkLogShow(b *testing.B) {
	for _, count := range []int{1, 1000, 10000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			dir := b.TempDir()
			root := filepath.Join(dir, "state")
			store, err := storelocal.Open(root)
			if err != nil {
				b.Fatal(err)
			}
			target := testLogRecord()
			for i := 0; i < count; i++ {
				record := target
				if i != 0 {
					record.ID = fmt.Sprintf("b%063x", i)
				}
				if _, err := storage.Publish(store, record, strings.NewReader("small log\n")); err != nil {
					b.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				b.Fatal(err)
			}
			for _, prefix := range []string{target.ID[:2], target.ID[:8], target.ID} {
				b.Run(fmt.Sprintf("prefix-%d", len(prefix)), func(b *testing.B) {
					args := []string{"--storage-root", root, "log", "show", prefix, "--non-interactive"}
					options := Options{
						Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"),
						Stdout: io.Discard, Stderr: io.Discard,
						LookupEnv: func(string) (string, bool) { return "", false },
					}
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						if code := Execute(context.Background(), args, options); code != 0 {
							b.Fatalf("log show exited with %d", code)
						}
					}
				})
			}
		})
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
