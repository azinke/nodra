package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/cache"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
)

func publishCLITestRecord(t *testing.T, root, kind, id, content string, created, expires time.Time) storage.Record {
	t.Helper()
	store, err := storelocal.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	publishExpiry := expires
	if !publishExpiry.IsZero() && !publishExpiry.After(time.Now()) {
		publishExpiry = time.Now().Add(time.Hour)
	}
	record, publishErr := storage.Publish(store, storage.Record{
		Version: 1, Kind: kind, ID: id, Created: created, Expires: publishExpiry,
	}, strings.NewReader(content))
	if err := errors.Join(publishErr, store.Close()); err != nil {
		t.Fatal(err)
	}
	if !expires.IsZero() && !expires.After(time.Now()) {
		record.Expires = expires
		expireStoredRecord(t, root, record, expires)
	}
	return record
}

func TestStorageStatsDoesNotPruneAndReportsDeduplication(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	now := time.Now().UTC()
	record := publishCLITestRecord(t, state, "logs", strings.Repeat("a", 64), "shared", now.Add(-48*time.Hour), now.Add(-time.Hour))
	publishCLITestRecord(t, state, "cache", strings.Repeat("b", 64), "shared", now.Add(-time.Hour), now.Add(time.Hour))

	code, stdout, stderr := logInvocation(t, dir, "storage", "stats", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"unique_blob_bytes":6`) ||
		!strings.Contains(stdout, `"expired_records":1`) {
		t.Fatalf("stats: %d %q %q", code, stdout, stderr)
	}
	store, err := storelocal.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("logs", record.ID, time.Time{}); err != nil {
		t.Fatalf("stats pruned expired record: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStoragePruneDryRunAgeKindsAndArtifactAlias(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	now := time.Now().UTC()
	old := now.Add(-40 * 24 * time.Hour)
	future := now.Add(24 * time.Hour)
	cacheRecord := publishCLITestRecord(t, state, "cache", strings.Repeat("a", 64), "cache-bytes", old, future)
	logRecord := publishCLITestRecord(t, state, "logs", strings.Repeat("b", 64), "log-bytes", old, future)
	manifest := publishCLITestRecord(t, state, "artifacts", strings.Repeat("c", 64), "manifest-bytes", old, future)
	fileRecord := publishCLITestRecord(t, state, "artifactfiles", strings.Repeat("d", 64), "file-bytes", old, future)

	code, stdout, stderr := logInvocation(t, dir, "storage", "prune", "--older-than", "4w", "--kind", "cache", "--dry-run", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"older_records":1`) || !strings.Contains(stdout, `"dry_run":true`) {
		t.Fatalf("dry run: %d %q %q", code, stdout, stderr)
	}
	store, err := storelocal.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("cache", cacheRecord.ID, time.Time{}); err != nil {
		t.Fatalf("dry-run removed cache: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr = logInvocation(t, dir, "storage", "prune", "--older-than", "4w", "--kind", "cache", "--yes", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"older_records":1`) {
		t.Fatalf("age prune: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "artifact", "prune", "--older-than", "4w", "--yes", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"older_records":2`) {
		t.Fatalf("artifact prune alias: %d %q %q", code, stdout, stderr)
	}
	store, err = storelocal.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("logs", logRecord.ID, time.Time{}); err != nil {
		t.Fatalf("kind filter removed log: %v", err)
	}
	for _, item := range []struct{ kind, id string }{{"cache", cacheRecord.ID}, {"artifacts", manifest.ID}, {"artifactfiles", fileRecord.ID}} {
		if _, err := store.Lookup(item.kind, item.id, time.Time{}); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("%s remains: %v", item.kind, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLogPruneRemovesExpiredRecords(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	now := time.Now().UTC()
	record := publishCLITestRecord(t, state, "logs", strings.Repeat("e", 64), "old", now.Add(-48*time.Hour), now.Add(-time.Hour))
	code, stdout, stderr := logInvocation(t, dir, "log", "prune", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"expired_records":1`) {
		t.Fatalf("log prune alias: %d %q %q", code, stdout, stderr)
	}
	store, err := storelocal.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Lookup("logs", record.ID, time.Time{}); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expired log remains: %v", err)
	}
}

func TestCachePruneAliasAndAgeConfirmation(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	now := time.Now().UTC()
	expired := publishCLITestRecord(t, state, "cache", strings.Repeat("f", 64), "expired", now.Add(-48*time.Hour), now.Add(-time.Hour))
	old := publishCLITestRecord(t, state, "cache", strings.Repeat("1", 64), "old", now.Add(-40*24*time.Hour), now.Add(24*time.Hour))

	code, stdout, stderr := logInvocation(t, dir, "cache", "prune", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"expired_records":1`) {
		t.Fatalf("cache prune alias: %d %q %q", code, stdout, stderr)
	}
	code, stdout, _ = logInvocation(t, dir, "cache", "prune", "--older-than", "4w", "--format", "json")
	if code != 2 || !strings.Contains(stdout, "requires --yes") {
		t.Fatalf("age prune without confirmation: %d %q", code, stdout)
	}
	code, stdout, stderr = logInvocation(t, dir, "cache", "prune", "--older-than", "4w", "--yes", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"older_records":1`) {
		t.Fatalf("age prune with confirmation: %d %q %q", code, stdout, stderr)
	}
	store, err := storelocal.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, record := range []storage.Record{expired, old} {
		if _, err := store.Lookup("cache", record.ID, time.Time{}); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("cache record remains: %v", err)
		}
	}
	code, stdout, _ = logInvocation(t, dir, "cache", "prune", "--kind", "run", "--older-than", "4w", "--dry-run", "--format", "json")
	if code != 2 || !strings.Contains(stdout, "unknown flag: --kind") {
		t.Fatalf("cache alias accepted a different kind: %d %q", code, stdout)
	}
}

func TestStorageAgePruneRefusesWhileRunIsActive(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	now := time.Now().UTC()
	publishCLITestRecord(t, state, "cache", strings.Repeat("2", 64), "old", now.Add(-40*24*time.Hour), now.Add(time.Hour))
	store, err := storelocal.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	release, err := store.AcquireRunLease()
	if err != nil {
		t.Fatal(err)
	}
	code, stdout, _ := logInvocation(t, dir, "storage", "prune", "--older-than", "4w", "--yes", "--format", "json")
	_ = release()
	_ = store.Close()
	if code != 3 || !strings.Contains(stdout, storelocal.ErrActiveRuns.Error()) {
		t.Fatalf("age prune during run: %d %s", code, stdout)
	}
}

func TestCacheRemoveAlias(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	store, err := storelocal.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	caches, err := storage.NewCache(store)
	if err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "cached.txt"), []byte("cache data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cache.Save(context.Background(), caches, storeScope(settings.Settings{Workspace: dir}), "deps", source, []string{"cached.txt"}, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := logInvocation(t, dir, "cache", "remove", "deps", "--yes", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("cache remove: %d %q %q", code, stdout, stderr)
	}
	var result struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if result.Data["removed"] != true {
		t.Fatalf("cache was not removed: %s", stdout)
	}
}
