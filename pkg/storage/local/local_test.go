package local

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/storage"
)

func testID(value string) string {
	hash := sha256.Sum256([]byte(value))
	return hex.EncodeToString(hash[:])
}

func testStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func testRecord(name string, expires time.Time) storage.Record {
	return storage.Record{Version: 1, ID: testID(name), Kind: "logs", Created: time.Now().Add(-time.Hour), Expires: expires}
}

func TestDeduplicationExpirationAndSharedBlobs(t *testing.T) {
	store := testStore(t)
	now := time.Now()
	store.now = func() time.Time { return now.Add(-2 * time.Minute) }
	expired, err := storage.Publish(store, testRecord("old", now.Add(-time.Minute)), strings.NewReader("same content"))
	if err != nil {
		t.Fatal(err)
	}
	retained, err := storage.Publish(store, testRecord("live", now.Add(30*24*time.Hour)), strings.NewReader("same content"))
	if err != nil {
		t.Fatal(err)
	}
	if expired.Blob != retained.Blob || retained.Blob != testID("same content") {
		t.Fatalf("identical bytes did not deduplicate: %v %v", expired, retained)
	}
	store.now = func() time.Time { return now }
	if err := store.Prune(now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("logs", expired.ID[:8], now); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expired record remained available: %v", err)
	}
	record, err := store.Lookup("logs", retained.ID[:8], now)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := store.Read(record, &output); err != nil || output.String() != "same content" {
		t.Fatalf("shared blob lost on expiration: %q, %v", output.String(), err)
	}
	if err := store.Prune(now.Add(31 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	blobs, err := store.entries("blobs")
	if err != nil || len(blobs) != 0 {
		t.Fatalf("expired unreferenced blob not collected: %v, %v", blobs, err)
	}
}

func TestCorruptionIsReportedBeforeReplay(t *testing.T) {
	store := testStore(t)
	record, err := storage.Publish(store, testRecord("a", time.Now().Add(time.Hour)), strings.NewReader("original"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.path, "blobs", record.Blob), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := store.Read(record, &output); err == nil || !strings.Contains(err.Error(), "corrupt blob") || output.Len() != 0 {
		t.Fatalf("corruption replayed as content: %v, %q", err, output.String())
	}
	if _, err := storage.Publish(store, testRecord("b", time.Now().Add(time.Hour)), strings.NewReader("original")); err == nil {
		t.Fatal("corrupt existing blob was silently reused")
	}
}

func TestAmbiguousAndInvalidPrefixes(t *testing.T) {
	store := testStore(t)
	var ids []string
	for _, suffix := range []string{"0", "1", "2"} {
		record := testRecord(suffix, time.Now().Add(time.Hour))
		record.ID = "12345678" + strings.Repeat(suffix, 56)
		ids = append(ids, record.ID)
		if _, err := storage.Publish(store, record, strings.NewReader(suffix)); err != nil {
			t.Fatal(err)
		}
	}
	for _, prefix := range []string{"12", "123", "12345678"} {
		_, err := store.Lookup("logs", prefix, time.Now())
		var ambiguous *storage.AmbiguousIDError
		if !errors.Is(err, storage.ErrAmbiguous) || !errors.As(err, &ambiguous) {
			t.Fatalf("ambiguous prefix %q: %v", prefix, err)
		}
		if strings.Join(ambiguous.IDs, ",") != strings.Join(ids, ",") {
			t.Fatalf("incomplete ambiguity: %v", ambiguous)
		}
		for _, id := range ids {
			if !strings.Contains(err.Error(), id) {
				t.Fatalf("ambiguity error omitted %s: %v", id, err)
			}
		}
	}
	for _, prefix := range []string{"", "a", "../blobs", "abg", strings.Repeat("a", 65), "ABCDEF00"} {
		if _, err := store.Lookup("logs", prefix, time.Now()); !errors.Is(err, storage.ErrInvalidID) {
			t.Fatalf("invalid prefix %q: %v", prefix, err)
		}
	}
}

func TestShortPrefixesIgnoreExpiredRecords(t *testing.T) {
	store := testStore(t)
	now := time.Now()
	store.now = func() time.Time { return now.Add(-time.Minute) }
	live := testRecord("live", now.Add(time.Hour))
	live.ID = strings.Repeat("a", 64)
	expired := testRecord("expired", now)
	expired.ID = "aa" + strings.Repeat("b", 62)
	for _, record := range []storage.Record{live, expired} {
		if _, err := storage.Publish(store, record, strings.NewReader(record.ID)); err != nil {
			t.Fatal(err)
		}
	}
	for length := 2; length <= 64; length++ {
		record, err := store.Lookup("logs", live.ID[:length], now)
		if err != nil || record.ID != live.ID {
			t.Fatalf("prefix length %d: record=%+v error=%v", length, record, err)
		}
	}
}

func TestListFiltersExpiryAndKindAndOrdersRecords(t *testing.T) {
	store := testStore(t)
	now := time.Now()
	store.now = func() time.Time { return now.Add(-time.Minute) }
	created := now.Add(-time.Hour)
	var published []storage.Record
	for index, item := range []struct {
		kind    string
		id      string
		created time.Time
		expires time.Time
	}{
		{"runs", strings.Repeat("a", 32), created, now.Add(time.Hour)},
		{"runs", strings.Repeat("c", 32), created.Add(time.Minute), time.Time{}},
		{"runs", strings.Repeat("b", 32), created.Add(time.Minute), now.Add(time.Nanosecond)},
		{"runs", strings.Repeat("d", 32), created, now},
		{"runs", strings.Repeat("e", 32), created, now.Add(-time.Nanosecond)},
		{"logs", strings.Repeat("f", 64), created, time.Time{}},
	} {
		record := storage.Record{Version: 1, Kind: item.kind, ID: item.id, Created: item.created, Expires: item.expires}
		record, err := storage.Publish(store, record, strings.NewReader(fmt.Sprint(index)))
		if err != nil {
			t.Fatal(err)
		}
		published = append(published, record)
	}
	records, err := store.List("runs", now)
	if err != nil {
		t.Fatal(err)
	}
	want := []storage.Record{published[2], published[1], published[0]}
	if len(records) != len(want) {
		t.Fatalf("listed records: %+v; want %+v", records, want)
	}
	for index, record := range records {
		expected := want[index]
		if record.ID != expected.ID || record.Kind != expected.Kind || record.Blob != expected.Blob ||
			!record.Created.Equal(expected.Created) || !record.Expires.Equal(expected.Expires) {
			t.Fatalf("record %d: %+v; want %+v", index, record, expected)
		}
	}
	records, err = store.List("runs", now.Add(2*time.Hour))
	if err != nil || len(records) != 1 || records[0].ID != published[1].ID {
		t.Fatalf("later listing did not preserve only the non-expiring record: %+v, %v", records, err)
	}
}

func TestListEmptyAndInvalidKinds(t *testing.T) {
	store := testStore(t)
	now := time.Now()
	store.now = func() time.Time { return now.Add(-time.Minute) }
	for _, kind := range []string{"runs", "logs"} {
		if kind == "logs" {
			if err := store.directory(filepath.Join("records", kind)); err != nil {
				t.Fatal(err)
			}
		}
		records, err := store.List(kind, now)
		if err != nil || len(records) != 0 {
			t.Fatalf("empty kind %q: %+v, %v", kind, records, err)
		}
	}
	expired := testRecord("expired", now)
	if _, err := storage.Publish(store, expired, strings.NewReader("expired")); err != nil {
		t.Fatal(err)
	}
	if records, err := store.List("logs", now); err != nil || len(records) != 0 {
		t.Fatalf("expired-only kind: %+v, %v", records, err)
	}
	for _, kind := range []string{"", "../runs", "Runs", strings.Repeat("a", 33)} {
		if records, err := store.List(kind, now); !errors.Is(err, storage.ErrInvalidID) || len(records) != 0 {
			t.Fatalf("invalid kind %q: %+v, %v", kind, records, err)
		}
	}
}

func TestListReportsRecordAndDirectoryErrors(t *testing.T) {
	for _, problem := range []string{"corrupt", "oversized", "identity", "invalid name", "directory"} {
		t.Run(problem, func(t *testing.T) {
			store := testStore(t)
			now := time.Now()
			for _, id := range []string{strings.Repeat("a", 64), strings.Repeat("b", 64)} {
				record := testRecord(id, now.Add(time.Hour))
				record.ID = id
				if _, err := storage.Publish(store, record, strings.NewReader(id)); err != nil {
					t.Fatal(err)
				}
			}
			directory := filepath.Join(store.path, "records", "logs")
			name := filepath.Join(directory, strings.Repeat("b", 64)+".json")
			switch problem {
			case "corrupt":
				if err := os.WriteFile(name, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			case "oversized":
				if err := os.WriteFile(name, bytes.Repeat([]byte(" "), maxRecordBytes+1), 0600); err != nil {
					t.Fatal(err)
				}
			case "identity":
				if err := os.Rename(name, filepath.Join(directory, strings.Repeat("c", 64)+".json")); err != nil {
					t.Fatal(err)
				}
			case "invalid name":
				if err := os.WriteFile(filepath.Join(directory, "unexpected"), []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Rename(directory, directory+"saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(directory, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if records, err := store.List("logs", now); err == nil || len(records) != 0 {
				t.Fatalf("returned partial records or ignored %s: %+v, %v", problem, records, err)
			}
		})
	}
}

func TestUpdateReplacesRunAtomicallyAndPreservesRetention(t *testing.T) {
	store := testStore(t)
	now := time.Now()
	initial := testRecord("run", now.Add(time.Hour))
	initial.Kind, initial.ID = "runs", strings.Repeat("a", 32)
	initial, err := storage.Publish(store, initial, strings.NewReader("initial"))
	if err != nil {
		t.Fatal(err)
	}
	stale := initial
	initial.Created, initial.Expires = now, now.Add(2*time.Hour)
	updated, err := store.Update(initial, strings.NewReader("terminal"))
	if err != nil {
		t.Fatal(err)
	}
	if !updated.Created.Equal(stale.Created) || !updated.Expires.Equal(stale.Expires) {
		t.Fatalf("update changed retention: initial=%+v updated=%+v", stale, updated)
	}
	if _, err := store.Update(stale, strings.NewReader("lost update")); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("stale update accepted: %v", err)
	}
	if err := store.Read(stale, io.Discard); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("stale blob replayed: %v", err)
	}
	if err := store.Prune(now); err != nil {
		t.Fatal(err)
	}
	record, err := store.Lookup("runs", "aa", now)
	if err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	if err := store.Read(record, &data); err != nil || data.String() != "terminal" {
		t.Fatalf("updated snapshot not retained: %q, %v", data.String(), err)
	}
	if _, err := store.root.Lstat(filepath.Join("blobs", stale.Blob)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old blob not collected: %v", err)
	}
	if _, err := storage.Publish(store, stale, strings.NewReader("duplicate")); err == nil {
		t.Fatal("ordinary publication replaced an existing record")
	}
}

func TestConcurrentPublishingPruningAndActiveStageLease(t *testing.T) {
	store := testStore(t)
	staged, err := store.NewWriter()
	if err != nil {
		t.Fatal(err)
	}
	stage := staged.(*writer)
	old := time.Now().Add(-31 * 24 * time.Hour)
	if err := os.Chtimes(filepath.Join(store.path, stage.name), old, old); err != nil {
		t.Fatal(err)
	}
	if err := store.Prune(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Write([]byte("still active")); err != nil {
		t.Fatalf("pruning removed a leased stage: %v", err)
	}
	if err := stage.Close(); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for index := 0; index < 8; index++ {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			record, err := storage.Publish(store, testRecord(fmt.Sprint(index), time.Now().Add(time.Hour)), strings.NewReader("shared"))
			if err == nil {
				err = store.Read(record, io.Discard)
			}
			if err == nil {
				err = store.Prune(time.Now())
			}
			if err != nil {
				t.Error(err)
			}
		}(index)
	}
	workers.Wait()
	entries, err := store.entries("blobs")
	if err != nil || len(entries) != 1 {
		t.Fatalf("concurrent deduplication: %v, %v", entries, err)
	}
}

type blockedOutput struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (output *blockedOutput) Write(data []byte) (int, error) {
	output.once.Do(func() { close(output.started) })
	<-output.release
	return len(data), nil
}

func TestSlowReplayDoesNotBlockPublicationOrLoseLeasedBlob(t *testing.T) {
	store := testStore(t)
	now := time.Now()
	record, err := storage.Publish(store, testRecord("streamed", now.Add(time.Hour)), strings.NewReader("streamed"))
	if err != nil {
		t.Fatal(err)
	}
	output := &blockedOutput{started: make(chan struct{}), release: make(chan struct{})}
	var release sync.Once
	defer release.Do(func() { close(output.release) })
	finished := make(chan error, 1)
	go func() { finished <- store.Read(record, output) }()
	select {
	case <-output.started:
	case <-time.After(5 * time.Second):
		t.Fatal("replay did not start")
	}
	published := make(chan error, 1)
	go func() {
		pinned := testRecord("pinned", time.Time{})
		pinned.Kind = "artifacts"
		_, err := storage.Publish(store, pinned, strings.NewReader("pinned"))
		published <- err
	}()
	select {
	case err := <-published:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("slow replay blocked unrelated publication")
	}
	if err := store.Prune(now.Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.root.Lstat(filepath.Join("blobs", record.Blob)); err != nil {
		t.Fatalf("pruning removed an active replay: %v", err)
	}
	release.Do(func() { close(output.release) })
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if err := store.Prune(now.Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	blobs, err := store.entries("blobs")
	if err != nil || len(blobs) != 1 {
		t.Fatalf("pruning failed to preserve only the pinned artifact: %v %v", blobs, err)
	}
}

func TestRunUpdatePreservesActiveReplayLease(t *testing.T) {
	store := testStore(t)
	initial := testRecord("snapshot", time.Now().Add(time.Hour))
	initial.Kind, initial.ID = "runs", strings.Repeat("c", 32)
	initial, err := storage.Publish(store, initial, strings.NewReader("initial"))
	if err != nil {
		t.Fatal(err)
	}
	output := &blockedOutput{started: make(chan struct{}), release: make(chan struct{})}
	var release sync.Once
	defer release.Do(func() { close(output.release) })
	finished := make(chan error, 1)
	go func() { finished <- store.Read(initial, output) }()
	select {
	case <-output.started:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot replay did not start")
	}
	if _, err := store.Update(initial, strings.NewReader("terminal")); err != nil {
		t.Fatal(err)
	}
	if err := store.Prune(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.root.Lstat(filepath.Join("blobs", initial.Blob)); err != nil {
		t.Fatalf("update/prune lost a leased snapshot: %v", err)
	}
	release.Do(func() { close(output.release) })
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if err := store.Prune(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.root.Lstat(filepath.Join("blobs", initial.Blob)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("released old snapshot was not collected: %v", err)
	}
}

func TestUpdateDoesNotResurrectExpiredOrMissingRecord(t *testing.T) {
	store := testStore(t)
	now := time.Now()
	store.now = func() time.Time { return now.Add(-time.Minute) }
	record := testRecord("expired-run", now)
	record.Kind, record.ID = "runs", strings.Repeat("d", 32)
	expired, err := storage.Publish(store, record, strings.NewReader("expired"))
	if err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return now }
	if _, err := store.Update(expired, strings.NewReader("resurrected")); !errors.Is(err, storage.ErrExpired) {
		t.Fatalf("expired update: %v", err)
	}
	if err := store.Prune(now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(expired, strings.NewReader("recreated")); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing update: %v", err)
	}
	record.Kind, record.Expires = "logs", now.Add(time.Hour)
	if _, err := storage.Publish(store, record, strings.NewReader("invalid ID")); err == nil {
		t.Fatal("32-character run-ID validation was incorrectly applied to logs")
	}
}

func TestAbandonedStageIsCollectedAndUnsafePathsAreRejected(t *testing.T) {
	store := testStore(t)
	file, name, err := store.temporary()
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-31 * 24 * time.Hour)
	if err := os.Chtimes(filepath.Join(store.path, name), old, old); err != nil {
		t.Fatal(err)
	}
	if err := store.Prune(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned stage not collected: %v", err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Chmod(filepath.Join(store.path, "blobs"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := store.directory("blobs"); err == nil {
		t.Fatal("accepted non-private storage")
	}
	root, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "store")); err != nil {
		t.Fatal(err)
	}
	if opened, err := Open(root); err == nil {
		opened.Close()
		t.Fatal("followed a storage-root symlink")
	}
}
