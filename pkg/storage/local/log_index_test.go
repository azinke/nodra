package local

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/storage"
	bolt "go.etcd.io/bbolt"
)

func TestLogIndexMigrationAndReopen(t *testing.T) {
	for _, state := range []string{"missing", "interrupted", "empty"} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			store, err := Open(root)
			if err != nil {
				t.Fatal(err)
			}
			var records []storage.Record
			for _, name := range []string{"first", "second"} {
				record, err := storage.Publish(store, testRecord(name, time.Time{}), strings.NewReader(name))
				if err != nil {
					t.Fatal(err)
				}
				records = append(records, record)
			}
			if err := store.root.Remove(logIndexName); err != nil {
				t.Fatal(err)
			}
			if state == "interrupted" {
				if err := store.locked(func() error {
					return store.withLogIndexLocked(false, func(*bolt.DB) error { return nil })
				}); err != nil {
					t.Fatal(err)
				}
			}
			if state == "empty" {
				if err := os.WriteFile(filepath.Join(store.path, logIndexName), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err = Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := store.Close(); err != nil {
					t.Error(err)
				}
			}()
			for _, expected := range records {
				record, err := store.Lookup("logs", expected.ID[:8], store.Now())
				if err != nil || record.ID != expected.ID {
					t.Fatalf("migrated lookup: %+v, %v", record, err)
				}
				if err := store.Read(record, io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			// A current index must not relist records/logs: a rescan would reject
			// this entry, which is hidden by restoring the directory stamp.
			directory := filepath.Join(store.path, "records", "logs")
			info, err := os.Stat(directory)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(directory, "unexpected"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(directory, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Lookup("logs", records[0].ID[:8], store.Now()); err != nil {
				t.Fatalf("lookup rescanned indexed records: %v", err)
			}
		})
	}
}

func logIndexIsCurrent(t *testing.T, store *Store) bool {
	t.Helper()
	stamp, err := store.logRecordsStamp()
	if err != nil {
		t.Fatal(err)
	}
	current := false
	if err := store.locked(func() error {
		return store.withLogIndexLocked(true, func(db *bolt.DB) error {
			return db.View(func(tx *bolt.Tx) error {
				current = logIndexCurrent(tx, stamp)
				return nil
			})
		})
	}); err != nil {
		t.Fatal(err)
	}
	return current
}

// Writers that do not maintain the index, such as older nod versions, must
// not make indexed prefix lookups miss their records.
func TestLogIndexRebuildsAfterUnindexedChanges(t *testing.T) {
	store := testStore(t)
	indexed, err := storage.Publish(store, testRecord("indexed", time.Time{}), strings.NewReader("indexed"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("logs", indexed.ID[:8], store.Now()); err != nil {
		t.Fatal(err)
	}
	unindexed := indexed
	unindexed.ID = "c" + indexed.ID[1:]
	if unindexed.ID == indexed.ID {
		unindexed.ID = "d" + indexed.ID[1:]
	}
	data, err := json.Marshal(unindexed)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(store.path, "records", "logs")
	path := filepath.Join(directory, unindexed.ID+".json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	record, err := store.Lookup("logs", unindexed.ID[:8], store.Now())
	if err != nil || record.ID != unindexed.ID {
		t.Fatalf("lookup missed an unindexed record: %+v, %v", record, err)
	}

	// Unrelated files cannot match a valid prefix and must not break lookups.
	junk := filepath.Join(directory, "unexpected")
	if err := os.WriteFile(junk, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if record, err := store.Lookup("logs", indexed.ID[:8], store.Now()); err != nil || record.ID != indexed.ID {
		t.Fatalf("unrelated file blocked prefix lookup: %+v, %v", record, err)
	}
	if err := os.Remove(junk); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("logs", unindexed.ID[:8], store.Now()); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("lookup returned an externally removed record: %v", err)
	}
	if _, err := store.Lookup("logs", indexed.ID[:8], store.Now()); err != nil {
		t.Fatalf("rebuild did not recover: %v", err)
	}
}

func TestLogIndexDanglingCandidatesAndPrune(t *testing.T) {
	store := testStore(t)
	live := testRecord("live", time.Time{})
	live.ID = "aaa" + strings.Repeat("0", 61)
	if _, err := storage.Publish(store, live, strings.NewReader("live")); err != nil {
		t.Fatal(err)
	}
	var missing []string
	for _, suffix := range []string{"b", "c", "d"} {
		id := "aa" + suffix + strings.Repeat("0", 61)
		missing = append(missing, id)
		if err := store.locked(func() error { return store.indexLogLocked(id) }); err != nil {
			t.Fatal(err)
		}
	}
	record, err := store.Lookup("logs", "aa", store.Now())
	if err != nil || record.ID != live.ID {
		t.Fatalf("dangling candidate made live log ambiguous: %+v, %v", record, err)
	}
	if err := store.Prune(store.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.locked(func() error {
		return store.withLogIndexLocked(true, func(db *bolt.DB) error {
			return db.View(func(tx *bolt.Tx) error {
				for _, id := range missing {
					if tx.Bucket(logIndexBucket).Get([]byte(id)) != nil {
						t.Errorf("prune retained dangling index entry %s", id)
					}
				}
				return nil
			})
		})
	}); err != nil {
		t.Fatal(err)
	}
	removed, err := store.DeleteRecord("logs", live.ID)
	if err != nil || !removed {
		t.Fatalf("delete: %v, %v", removed, err)
	}
	if _, err := store.Lookup("logs", "aa", store.Now()); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("deleted log remained indexed: %v", err)
	}
	if _, err := storage.Publish(store, live, strings.NewReader("recreated")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("logs", "aa", store.Now()); err != nil {
		t.Fatalf("recreated log not indexed: %v", err)
	}
}

func TestLogIndexRepairsCorruptionAndReportsUnsafePaths(t *testing.T) {
	for _, problem := range []string{"corrupt", "symlink", "permissions"} {
		t.Run(problem, func(t *testing.T) {
			if runtime.GOOS == "windows" && problem != "corrupt" {
				t.Skip("Unix permissions and symlink privileges")
			}
			store := testStore(t)
			record, err := storage.Publish(store, testRecord("indexed", time.Time{}), strings.NewReader("log"))
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(store.path, logIndexName)
			switch problem {
			case "corrupt":
				if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Rename(path, path+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(logIndexName+".saved", path); err != nil {
					t.Fatal(err)
				}
			case "permissions":
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			}
			if problem == "corrupt" {
				// The derived index is replaced instead of blocking records.
				if found, err := store.Lookup("logs", record.ID[:8], store.Now()); err != nil || found.ID != record.ID {
					t.Fatalf("corrupt index was not rebuilt: %+v, %v", found, err)
				}
				if _, err := storage.Publish(store, testRecord("new", time.Time{}), strings.NewReader("new")); err != nil {
					t.Fatalf("publication after index repair: %v", err)
				}
				return
			}
			if _, err := store.Lookup("logs", record.ID[:8], store.Now()); err == nil || errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("invalid index reported as missing log: %v", err)
			}
			// Full IDs still address the authoritative record directly.
			if _, err := store.Lookup("logs", record.ID, store.Now()); err != nil {
				t.Fatalf("full-ID lookup depended on index: %v", err)
			}
			if _, err := storage.Publish(store, testRecord("new", time.Time{}), strings.NewReader("new")); err != nil {
				t.Fatalf("invalid derived index blocked publication: %v", err)
			}
		})
	}
}

// A publication whose index update fails must not be certified by restamping.
func TestLogIndexFailedInsertionIsNotCertified(t *testing.T) {
	store := testStore(t)
	first, err := storage.Publish(store, testRecord("first", time.Time{}), strings.NewReader("first"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("logs", first.ID[:8], store.Now()); err != nil {
		t.Fatal(err)
	}
	// A malformed entry with a valid hex prefix makes the index rebuild fail.
	junk := first.ID[:2] + "-unexpected"
	if err := os.WriteFile(filepath.Join(store.path, "records", "logs", junk), nil, 0600); err != nil {
		t.Fatal(err)
	}
	second, err := storage.Publish(store, testRecord("second", time.Time{}), strings.NewReader("second"))
	if err != nil {
		t.Fatalf("index failure blocked publication: %v", err)
	}
	if _, err := store.Lookup("logs", second.ID[:8], store.Now()); err == nil || errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("uncertified index hid the published log: %v", err)
	}
}
