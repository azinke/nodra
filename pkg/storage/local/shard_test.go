package local

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/storage"
)

func TestBlobShardPlacement(t *testing.T) {
	store := testStore(t)
	record, err := storage.Publish(store, testRecord("sharded", time.Time{}), strings.NewReader("content"))
	if err != nil {
		t.Fatal(err)
	}
	digest := testID("content")
	if record.Blob != digest {
		t.Fatalf("digest changed: %q", record.Blob)
	}
	name := filepath.Join("blobs", digest[:2], digest[2:])
	data, err := os.ReadFile(filepath.Join(store.path, name))
	if err != nil || string(data) != "content" {
		t.Fatalf("sharded content: %q, %v", data, err)
	}
	if _, err := store.root.Lstat(filepath.Join("blobs", digest)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new publication created a flat blob: %v", err)
	}
	if _, err := store.root.Lstat(filepath.Join("records", record.Kind, record.ID+".json")); err != nil {
		t.Fatalf("record layout changed: %v", err)
	}
	if runtime.GOOS != "windows" {
		for name, mode := range map[string]os.FileMode{filepath.Dir(name): 0700, name: 0600} {
			info, err := store.root.Lstat(name)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != mode {
				t.Fatalf("%s permissions: %o", name, info.Mode().Perm())
			}
		}
	}
}

func TestPruneShardedBlobs(t *testing.T) {
	store := testStore(t)
	now := time.Now()
	var retained []storage.Record
	var retainedPaths []string
	var removed []string
	for _, payload := range []string{"retained", "unreferenced"} {
		record, err := storage.Publish(store, testRecord(payload, time.Time{}), strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		name := blobPath(record.Blob)
		if payload == "retained" {
			retained = append(retained, record)
			retainedPaths = append(retainedPaths, name)
		} else {
			if err := store.root.Remove(filepath.Join("records", record.Kind, record.ID+".json")); err != nil {
				t.Fatal(err)
			}
			removed = append(removed, name, filepath.Dir(name))
		}
	}
	if err := store.Prune(now); err != nil {
		t.Fatal(err)
	}
	for _, name := range removed {
		if _, err := store.root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unreferenced %s remains: %v", name, err)
		}
	}
	for _, record := range retained {
		if err := store.Read(record, io.Discard); err != nil {
			t.Fatalf("retained blob lost: %v", err)
		}
	}
	for _, name := range retainedPaths {
		if _, err := store.root.Lstat(name); err != nil {
			t.Fatalf("retained %s lost: %v", name, err)
		}
	}
}

func TestOpenMigratesFlatBlobs(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	var records []storage.Record
	for _, payload := range []string{"legacy", "duplicate", "corrupt", "unrecoverable"} {
		record, err := storage.Publish(store, testRecord(payload, time.Time{}), strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
		flat := filepath.Join(store.path, "blobs", record.Blob)
		content := payload
		if payload == "unrecoverable" {
			content = "garbage"
		}
		if err := os.WriteFile(flat, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		switch payload {
		case "legacy":
			if err := os.Remove(filepath.Join(store.path, blobPath(record.Blob))); err != nil {
				t.Fatal(err)
			}
		case "corrupt", "unrecoverable":
			if err := os.WriteFile(filepath.Join(store.path, blobPath(record.Blob)), []byte("garbage"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, record := range records {
		if _, err := store.root.Lstat(filepath.Join("blobs", record.Blob)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("flat blob remains: %v", err)
		}
		var output bytes.Buffer
		err := store.Read(record, &output)
		if record.ID == testID("unrecoverable") {
			if err == nil {
				t.Fatal("unrecoverable blob was readable")
			}
			continue
		}
		if err != nil || output.String() == "garbage" {
			t.Fatalf("migrated blob unreadable: %q, %v", output.String(), err)
		}
	}
	if err := store.Prune(time.Now()); err != nil {
		t.Fatalf("prune after migration: %v", err)
	}
}

func TestUnsafeShardIsRejected(t *testing.T) {
	for _, problem := range []string{"symlink", "permissions", "file", "corrupt blob"} {
		t.Run(problem, func(t *testing.T) {
			if runtime.GOOS == "windows" && (problem == "symlink" || problem == "permissions") {
				t.Skip("requires Unix permissions or symlinks")
			}
			store := testStore(t)
			record, err := storage.Publish(store, testRecord("unsafe", time.Time{}), strings.NewReader("safe"))
			if err != nil {
				t.Fatal(err)
			}
			shard := filepath.Join(store.path, "blobs", record.Blob[:2])
			switch problem {
			case "symlink":
				if err := os.Rename(shard, shard+"saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Base(shard)+"saved", shard); err != nil {
					t.Fatal(err)
				}
			case "permissions":
				if err := os.Chmod(shard, 0755); err != nil {
					t.Fatal(err)
				}
			case "file":
				if err := os.Remove(filepath.Join(store.path, blobPath(record.Blob))); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(shard); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(shard, nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "corrupt blob":
				if err := os.WriteFile(filepath.Join(store.path, blobPath(record.Blob)), []byte("corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var output bytes.Buffer
			if err := store.Read(record, &output); err == nil || output.Len() != 0 {
				t.Fatalf("unsafe shard replay succeeded: %q, %v", output.String(), err)
			}
			if _, err := storage.Publish(store, testRecord("duplicate", time.Time{}), strings.NewReader("safe")); err == nil {
				t.Fatal("unsafe shard publication succeeded")
			}
			if problem != "corrupt blob" {
				if err := store.Prune(time.Now()); err == nil {
					t.Fatal("pruning accepted unsafe shard")
				}
			}
		})
	}
}
