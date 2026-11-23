package local

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/storage"
)

func publishMaintenanceRecord(t *testing.T, store *Store, kind, id, content string, created, expires time.Time) storage.Record {
	t.Helper()
	publishExpiry := expires
	if !publishExpiry.IsZero() && !publishExpiry.After(time.Now()) {
		publishExpiry = time.Now().Add(time.Hour)
	}
	record, err := storage.Publish(store, storage.Record{
		Version: 1, Kind: kind, ID: testID(id), Created: created, Expires: publishExpiry,
	}, strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if !expires.IsZero() && !expires.After(time.Now()) {
		record.Expires = expires
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(store.path, "records", kind, record.ID+".json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return record
}

func TestStatsIncludesExpiredRecordsAndDeduplicatesBlobs(t *testing.T) {
	store := testStore(t)
	now := time.Now().UTC()
	publishMaintenanceRecord(t, store, "logs", "log", "shared", now.Add(-2*time.Hour), now.Add(-time.Hour))
	publishMaintenanceRecord(t, store, "cache", "cache", "shared", now.Add(-time.Hour), now.Add(time.Hour))

	stats, err := store.Stats(now)
	if err != nil {
		t.Fatal(err)
	}
	if got := stats.Kinds["log"]; got.Records != 1 || got.ExpiredRecords != 1 || got.LogicalBlobBytes != 6 || got.UniqueBlobBytes != 6 {
		t.Fatalf("log stats = %+v", got)
	}
	if got := stats.Kinds["cache"]; got.Records != 1 || got.ExpiredRecords != 0 || got.LogicalBlobBytes != 6 || got.UniqueBlobBytes != 6 {
		t.Fatalf("cache stats = %+v", got)
	}
	if stats.UniqueBlobBytes != 6 || stats.TotalBytes != stats.UniqueBlobBytes+stats.RecordBytes+stats.TemporaryBytes {
		t.Fatalf("store totals = %+v", stats)
	}
	if _, err := store.Lookup("logs", testID("log"), now); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("stats should not prune expired data: %v", err)
	}
	if _, err := store.Lookup("logs", testID("log"), time.Time{}); err != nil {
		t.Fatalf("expired record was removed by stats: %v", err)
	}
}

func TestPruneSelectedDryRunAndKindFilter(t *testing.T) {
	store := testStore(t)
	now := time.Now().UTC()
	expiredLog := publishMaintenanceRecord(t, store, "logs", "expired-log", "expired", now.Add(-72*time.Hour), now.Add(-time.Hour))
	expiredCache := publishMaintenanceRecord(t, store, "cache", "expired-cache", "expired", now.Add(-72*time.Hour), now.Add(-time.Hour))
	oldCache := publishMaintenanceRecord(t, store, "cache", "old-cache", "cache", now.Add(-72*time.Hour), now.Add(time.Hour))
	oldRun := publishMaintenanceRecord(t, store, "runs", "old-run", "run", now.Add(-72*time.Hour), now.Add(time.Hour))
	options := storage.PruneOptions{Before: now.Add(-48 * time.Hour), Kinds: []string{"cache"}}

	plan, err := store.PruneSelected(now, storage.PruneOptions{
		Before: options.Before, Kinds: options.Kinds, DryRun: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if plan.ExpiredRecords != 1 || plan.OlderRecords != 1 || plan.RecordsByKind["log"] != 0 ||
		plan.RecordsByKind["cache"] != 2 || plan.EstimatedReclaimableBytes != int64(len("cache")) {
		t.Fatalf("dry-run plan = %+v", plan)
	}
	if _, err := store.Lookup("logs", expiredLog.ID, time.Time{}); err != nil {
		t.Fatalf("dry-run removed expired record: %v", err)
	}
	if _, err := store.Lookup("cache", oldCache.ID, time.Time{}); err != nil {
		t.Fatalf("dry-run removed cache record: %v", err)
	}

	result, err := store.PruneSelected(now, options)
	if err != nil {
		t.Fatal(err)
	}
	if result.ExpiredRecords != 1 || result.OlderRecords != 1 || result.ReclaimedBlobBytes != int64(len("cache")) {
		t.Fatalf("prune result = %+v", result)
	}
	if record, err := store.Lookup("logs", expiredLog.ID, time.Time{}); err != nil {
		t.Fatalf("unselected expired log was removed: %v", err)
	} else if _, err := store.blobSize(record.Blob); err != nil {
		t.Fatalf("blob shared with unselected log was removed: %v", err)
	}
	if _, err := store.Lookup("cache", expiredCache.ID, time.Time{}); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expired cache remains: %v", err)
	}
	if _, err := store.Lookup("cache", oldCache.ID, time.Time{}); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("old cache remains: %v", err)
	}
	if _, err := store.Lookup("runs", oldRun.ID, time.Time{}); err != nil {
		t.Fatalf("unselected old run was removed: %v", err)
	}
}

func TestPrunePreservesRetainedRecords(t *testing.T) {
	store := testStore(t)
	now := time.Now().UTC()
	record := testRecord("pages generation", now.Add(time.Hour))
	record.Kind = "pages"
	record.Retain = true
	record.Created = now.Add(-time.Hour)
	record.Expires = time.Time{}
	published, err := storage.Publish(store, record, strings.NewReader("generation"))
	if err != nil {
		t.Fatal(err)
	}
	result, err := store.PruneSelected(now, storage.PruneOptions{
		Before: now.Add(-time.Minute), Kinds: []string{"pages"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ExpiredRecords != 0 || result.RecordsByKind["pages"] != 0 {
		t.Fatalf("retained record selected for pruning: %#v", result)
	}
	if _, err := store.Lookup("pages", published.ID, time.Time{}); err != nil {
		t.Fatalf("retained record was pruned: %v", err)
	}
	if err := store.ExpireRecord("pages", published.ID, now); err != nil {
		t.Fatal(err)
	}
	result, err = store.PruneSelected(now.Add(time.Second), storage.PruneOptions{Kinds: []string{"pages"}})
	if err != nil || result.ExpiredRecords != 1 {
		t.Fatalf("expired retained record prune = %#v, %v", result, err)
	}
}

func TestPruneArtifactKindIncludesFileRecords(t *testing.T) {
	store := testStore(t)
	now := time.Now().UTC()
	manifest := publishMaintenanceRecord(t, store, "artifacts", "manifest", "manifest bytes", now.Add(-48*time.Hour), now.Add(48*time.Hour))
	file := publishMaintenanceRecord(t, store, "artifactfiles", "file", "artifact bytes", now.Add(-48*time.Hour), now.Add(48*time.Hour))
	result, err := store.PruneSelected(now, storage.PruneOptions{
		Before: now.Add(-24 * time.Hour), Kinds: []string{"artifact"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.OlderRecords != 2 || result.RecordsByKind["artifact"] != 2 {
		t.Fatalf("artifact prune = %+v", result)
	}
	for _, item := range []struct{ kind, id string }{{"artifacts", manifest.ID}, {"artifactfiles", file.ID}} {
		if _, err := store.Lookup(item.kind, item.id, time.Time{}); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("%s record remains: %v", item.kind, err)
		}
	}
}

func TestOnlyUnfilteredPruneCollectsOrphanBlobsAndTemporaryFiles(t *testing.T) {
	store := testStore(t)
	now := time.Now().UTC()
	selected := publishMaintenanceRecord(t, store, "cache", "selected", "selected bytes", now.Add(-48*time.Hour), now.Add(time.Hour))
	orphan := publishMaintenanceRecord(t, store, "logs", "orphan", "orphan bytes", now.Add(-48*time.Hour), now.Add(time.Hour))
	if err := store.root.Remove(filepath.Join("records", orphan.Kind, orphan.ID+".json")); err != nil {
		t.Fatal(err)
	}
	dangling := publishMaintenanceRecord(t, store, "runs", "dangling", "missing bytes", now.Add(-48*time.Hour), now.Add(time.Hour))
	if err := store.root.Remove(blobPath(dangling.Blob)); err != nil {
		t.Fatal(err)
	}
	temporary := filepath.Join(store.path, "tmp", "abandoned")
	if err := os.WriteFile(temporary, []byte("temporary"), 0600); err != nil {
		t.Fatal(err)
	}
	oldTemporary := now.Add(-abandonedAfter - time.Hour)
	if err := os.Chtimes(temporary, oldTemporary, oldTemporary); err != nil {
		t.Fatal(err)
	}

	stats, err := store.Stats(now)
	if err != nil {
		t.Fatal(err)
	}
	if stats.OrphanBlobs != 1 || stats.OrphanBlobBytes != int64(len("orphan bytes")) || stats.MissingBlobRecords != 1 {
		t.Fatalf("orphan/dangling stats = %+v", stats)
	}

	options := storage.PruneOptions{Before: now.Add(-24 * time.Hour), Kinds: []string{"cache"}, DryRun: true}
	result, err := store.PruneSelected(now, options)
	if err != nil {
		t.Fatal(err)
	}
	if result.EstimatedReclaimableBytes != int64(len("selected bytes")) || result.TemporaryFiles != 0 {
		t.Fatalf("scoped cleanup included orphaned data: %+v", result)
	}
	if _, err := store.Lookup("cache", selected.ID, time.Time{}); err != nil {
		t.Fatalf("dry-run removed selected record: %v", err)
	}
	options.DryRun = false
	result, err = store.PruneSelected(now, options)
	if err != nil || result.ReclaimedBlobBytes != int64(len("selected bytes")) || result.RemovedTemporaryFiles != 0 {
		t.Fatalf("scoped cleanup: %+v, %v", result, err)
	}
	result, err = store.PruneSelected(now, storage.PruneOptions{DryRun: true})
	if err != nil || result.EstimatedReclaimableBytes != int64(len("orphan bytes")) || result.TemporaryFiles != 1 {
		t.Fatalf("unfiltered preview: %+v, %v", result, err)
	}
	result, err = store.PruneSelected(now, storage.PruneOptions{})
	if err != nil || result.ReclaimedBlobBytes != int64(len("orphan bytes")) || result.RemovedTemporaryFiles != 1 {
		t.Fatalf("unfiltered cleanup: %+v, %v", result, err)
	}
}

func TestRunAndMaintenanceLeasesExcludeEachOther(t *testing.T) {
	store := testStore(t)
	now := time.Now().UTC()
	cacheRecord := publishMaintenanceRecord(t, store, "cache", "leased-cache", "value", now, now.Add(time.Hour))
	releaseRun, err := store.AcquireRunLease()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AcquireMaintenanceLease(); !errors.Is(err, ErrActiveRuns) {
		t.Fatalf("maintenance with active run = %v", err)
	}
	if _, err := store.DeleteRecord("cache", cacheRecord.ID); !errors.Is(err, ErrActiveRuns) {
		t.Fatalf("delete with active run = %v", err)
	}
	if err := releaseRun(); err != nil {
		t.Fatal(err)
	}
	releaseMaintenance, err := store.AcquireMaintenanceLease()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AcquireRunLease(); !errors.Is(err, ErrMaintenanceInProgress) {
		t.Fatalf("run during maintenance = %v", err)
	}
	if err := releaseMaintenance(); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteRecordPreservesSharedBlob(t *testing.T) {
	store := testStore(t)
	now := time.Now().UTC()
	first := publishMaintenanceRecord(t, store, "cache", "cache-a", "shared", now, now.Add(time.Hour))
	second := publishMaintenanceRecord(t, store, "cache", "cache-b", "shared", now, now.Add(time.Hour))
	removed, err := store.DeleteRecord(first.Kind, first.ID)
	if err != nil || !removed {
		t.Fatalf("delete = %v, %v", removed, err)
	}
	if err := store.Read(second, io.Discard); err != nil {
		t.Fatalf("shared blob was removed: %v", err)
	}
	removed, err = store.DeleteRecord(first.Kind, first.ID)
	if err != nil || removed {
		t.Fatalf("repeat delete = %v, %v", removed, err)
	}
}

func TestExpireRecordOnlyShortensAndStaysValid(t *testing.T) {
	store := testStore(t)
	now := time.Now().UTC()
	finite := publishMaintenanceRecord(t, store, "cache", "cache-a", "a", now, now.Add(time.Hour))
	permanent := publishMaintenanceRecord(t, store, "cache", "cache-b", "b", now, time.Time{})
	if err := store.ExpireRecord("cache", finite.ID, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.ExpireRecord("cache", permanent.ID, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.ExpireRecord("cache", finite.ID, time.Time{}); err == nil {
		t.Fatal("zero expiry accepted")
	}
	got, err := store.Lookup("cache", finite.ID, time.Time{})
	if err != nil || !got.Expires.Equal(finite.Expires) {
		t.Fatalf("expiry extended: %#v, %v", got, err)
	}
	got, err = store.Lookup("cache", permanent.ID, time.Time{})
	if err != nil || !got.Expires.Equal(got.Created.Add(time.Nanosecond)) {
		t.Fatalf("expired record = %#v, %v", got, err)
	}
	if err := store.Prune(now); err != nil {
		t.Fatalf("prune after expiry: %v", err)
	}
}
