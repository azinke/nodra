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
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/cache"
	"github.com/azinke/nodra/pkg/pages"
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

func TestInspectionKeepsExpiredRecordsForPrune(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "state")
	now := time.Now()
	expired := publishCLITestRecord(t, root, "artifacts", strings.Repeat("a", 64), "expired", now.Add(-2*time.Hour), now.Add(-time.Hour))
	for _, test := range []struct {
		args []string
		code int
	}{
		{[]string{"runs"}, 0},
		{[]string{"artifact", "list"}, 0},
		{[]string{"pages", "list"}, 0},
		{[]string{"graph", "deadbeef"}, 2},
		{[]string{"inspect", "deadbeef"}, 2},
	} {
		code, stdout, stderr := logInvocation(t, dir, test.args...)
		if code != test.code {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", test.args, code, stdout, stderr)
		}
		store, err := storelocal.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		_, lookupErr := store.Lookup(expired.Kind, expired.ID, time.Time{})
		if err := errors.Join(lookupErr, store.Close()); err != nil {
			t.Fatalf("%v changed an unrelated record: %v", test.args, err)
		}
	}
	blob := filepath.Join(root, "store", "blobs", expired.Blob[:2], expired.Blob[2:])
	if _, err := os.Stat(blob); err != nil {
		t.Fatalf("inspection removed unrelated content: %v", err)
	}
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

func TestStoragePruneScopesExpiredAndOlderRecords(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	now := time.Now().UTC()
	old := now.Add(-40 * 24 * time.Hour)
	future := now.Add(24 * time.Hour)
	cacheRecord := publishCLITestRecord(t, state, "cache", strings.Repeat("a", 64), "cache-bytes", old, future)
	logRecord := publishCLITestRecord(t, state, "logs", strings.Repeat("b", 64), "log-bytes", old, future)
	manifest := publishCLITestRecord(t, state, "artifacts", strings.Repeat("c", 64), "manifest-bytes", old, future)
	fileRecord := publishCLITestRecord(t, state, "artifactfiles", strings.Repeat("d", 64), "file-bytes", old, future)
	expiredLog := publishCLITestRecord(t, state, "logs", strings.Repeat("e", 64), "expired-log", old, now.Add(-time.Hour))

	code, stdout, stderr := logInvocation(t, dir, "storage", "prune", "--older-than", "4w", "--kind", "cache", "--dry-run", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"older_records":1`) ||
		!strings.Contains(stdout, `"expired_records":0`) || !strings.Contains(stdout, `"dry_run":true`) {
		t.Fatalf("dry run: %d %q %q", code, stdout, stderr)
	}
	store, err := storelocal.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("cache", cacheRecord.ID, time.Time{}); err != nil {
		t.Fatalf("dry-run removed cache: %v", err)
	}
	if _, err := store.Lookup("logs", expiredLog.ID, time.Time{}); err != nil {
		t.Fatalf("dry-run removed expired log: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr = logInvocation(t, dir, "storage", "prune", "--older-than", "4w", "--kind", "cache", "--yes", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"older_records":1`) {
		t.Fatalf("age prune: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "storage", "prune", "--kind", "artifact", "--older-than", "4w", "--yes", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"older_records":2`) {
		t.Fatalf("artifact prune: %d %q %q", code, stdout, stderr)
	}
	store, err = storelocal.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("logs", logRecord.ID, time.Time{}); err != nil {
		t.Fatalf("kind filter removed log: %v", err)
	}
	if _, err := store.Lookup("logs", expiredLog.ID, time.Time{}); err != nil {
		t.Fatalf("unselected expired log was pruned: %v", err)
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

func TestStoragePruneAgeConfirmation(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	now := time.Now().UTC()
	expired := publishCLITestRecord(t, state, "cache", strings.Repeat("f", 64), "expired", now.Add(-48*time.Hour), now.Add(-time.Hour))
	old := publishCLITestRecord(t, state, "cache", strings.Repeat("1", 64), "old", now.Add(-40*24*time.Hour), now.Add(24*time.Hour))

	code, stdout, stderr := logInvocation(t, dir, "storage", "prune", "--kind", "cache", "--format", "json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"expired_records":1`) {
		t.Fatalf("cache prune: %d %q %q", code, stdout, stderr)
	}
	code, stdout, _ = logInvocation(t, dir, "storage", "prune", "--kind", "cache", "--older-than", "4w", "--format", "json")
	if code != 2 || !strings.Contains(stdout, "requires --yes") {
		t.Fatalf("age prune without confirmation: %d %q", code, stdout)
	}
	code, stdout, stderr = logInvocation(t, dir, "storage", "prune", "--kind", "cache", "--older-than", "4w", "--yes", "--format", "json")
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

}

func TestStoragePruneIncludesRetiredPages(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	store, err := storelocal.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := store.Now()
	oldID, activeID, expiredID := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("d", 64)
	for _, site := range []struct {
		id, content, prefix string
		created, expires    time.Time
	}{
		{oldID, "old site", "", now.Add(-time.Hour), time.Time{}},
		{activeID, "new site", "", now.Add(-time.Minute), time.Time{}},
		{expiredID, "expired site", "expired", now.Add(-time.Hour), now.Add(-time.Minute)},
	} {
		metadata, err := json.Marshal(map[string]any{
			"version": 1, "scope_digest": pages.ScopeDigest(dir), "publish": "public",
			"run_id": "run", "job": "pages", "attempt": 1, "files": 1, "bytes": len(site.content),
			"path_prefix": site.prefix, "expires": site.expires,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := storage.Publish(store, storage.Record{
			Version: 1, Kind: pages.Kind, ID: site.id, Created: site.created, Retain: true, Metadata: metadata,
		}, strings.NewReader(site.content)); err != nil {
			t.Fatal(err)
		}
	}
	expiredLog := publishCLITestRecord(t, state, "logs", strings.Repeat("c", 64), "expired log", now.Add(-2*time.Hour), now.Add(-time.Hour))
	prune := func(args ...string) ui.StoragePrune {
		t.Helper()
		code, stdout, stderr := logInvocation(t, dir, append([]string{"storage", "prune", "--format", "json"}, args...)...)
		if code != 0 || stderr != "" {
			t.Fatalf("storage prune %v: %d %s %s", args, code, stdout, stderr)
		}
		var result struct {
			Data ui.StoragePrune `json:"data"`
		}
		if err := json.Unmarshal([]byte(stdout), &result); err != nil {
			t.Fatal(err)
		}
		return result.Data
	}
	reclaimable := int64(len("old site") + len("expired site"))
	if preview := prune("--kind", "pages", "--dry-run"); preview.ExpiredRecords != 0 || preview.RetiredPages != 2 ||
		preview.RecordsByKind["pages"] != 2 || preview.EstimatedReclaimableBytes != reclaimable {
		t.Fatalf("Pages preview = %+v", preview)
	}
	if records, err := store.List(pages.Kind, time.Time{}); err != nil || len(records) != 3 {
		t.Fatalf("Pages preview modified storage: %d records, %v", len(records), err)
	}
	if result := prune("--kind", "pages"); result.ExpiredRecords != 0 || result.RetiredPages != 2 ||
		result.RecordsByKind["pages"] != 2 || result.ReclaimedBlobBytes != reclaimable {
		t.Fatalf("Pages prune = %+v", result)
	}
	if _, err := store.Lookup("logs", expiredLog.ID, time.Time{}); err != nil {
		t.Fatalf("Pages prune removed a log: %v", err)
	}
	for _, id := range []string{oldID, expiredID} {
		if _, err := store.Lookup(pages.Kind, id, time.Time{}); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("retired site %s remains: %v", id, err)
		}
	}
	if deployment, err := pages.Find(store, dir, activeID, time.Time{}); err != nil || deployment.ID != activeID {
		t.Fatalf("active site unavailable: %+v, %v", deployment, err)
	}
	if records, err := store.List(pages.Kind, time.Time{}); err != nil || len(records) != 3 {
		t.Fatalf("want the active site and two durable generation records: %d records, %v", len(records), err)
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
