package local

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/filelock"
	"github.com/azinke/nodra/internal/privatefs"
	"github.com/azinke/nodra/pkg/storage"
)

var (
	ErrActiveRuns            = errors.New("storage is busy with an active run or maintenance")
	ErrMaintenanceInProgress = errors.New("storage maintenance is in progress")
)

type recordFile struct {
	record storage.Record
	name   string
	size   int64
}

type pruneCandidate struct {
	recordFile
	expired bool
	retired bool
}

func logicalKind(kind string) string {
	switch kind {
	case "logs":
		return "log"
	case "runs":
		return "run"
	case "artifacts", "artifactfiles":
		return "artifact"
	default:
		return kind
	}
}

// Stats returns a consistent snapshot, including expired records that have not
// yet been pruned. It does not modify the store.
func (store *Store) Stats(now time.Time) (storage.Stats, error) {
	var result storage.Stats
	err := store.locked(func() error {
		result = storage.Stats{
			GeneratedAt: now.UTC(),
			Kinds:       make(map[string]storage.KindStats),
		}
		records, err := store.recordFilesLocked(true)
		if err != nil {
			return err
		}
		blobSizes, err := store.blobSizesLocked()
		if err != nil {
			return err
		}
		kindBlobs := make(map[string]map[string]bool)
		referencedBlobs := make(map[string]bool)
		for _, item := range records {
			record := item.record
			kind := logicalKind(record.Kind)
			stats := result.Kinds[kind]
			stats.Records++
			if !record.Expires.IsZero() && !now.Before(record.Expires) {
				stats.ExpiredRecords++
			}
			if stats.OldestCreated.IsZero() || record.Created.Before(stats.OldestCreated) {
				stats.OldestCreated = record.Created
			}
			if stats.NewestCreated.IsZero() || record.Created.After(stats.NewestCreated) {
				stats.NewestCreated = record.Created
			}
			if !record.Expires.IsZero() && now.Before(record.Expires) &&
				(stats.NextExpiry.IsZero() || record.Expires.Before(stats.NextExpiry)) {
				stats.NextExpiry = record.Expires
			}
			stats.RecordBytes += item.size
			result.RecordBytes += item.size

			blobSize, ok := blobSizes[record.Blob]
			if !ok {
				stats.MissingBlobRecords++
				result.MissingBlobRecords++
				result.Kinds[kind] = stats
				continue
			}
			referencedBlobs[record.Blob] = true
			stats.LogicalBlobBytes += blobSize
			if kindBlobs[kind] == nil {
				kindBlobs[kind] = make(map[string]bool)
			}
			if !kindBlobs[kind][record.Blob] {
				kindBlobs[kind][record.Blob] = true
				stats.UniqueBlobBytes += blobSize
			}
			result.Kinds[kind] = stats
		}

		for _, size := range blobSizes {
			result.UniqueBlobBytes += size
		}
		for digest, size := range blobSizes {
			if !referencedBlobs[digest] {
				result.OrphanBlobs++
				result.OrphanBlobBytes += size
			}
		}
		result.TemporaryFiles, result.TemporaryBytes, err = store.temporaryStatsLocked()
		if err != nil {
			return err
		}
		result.TotalBytes = result.UniqueBlobBytes + result.RecordBytes + result.TemporaryBytes
		return nil
	})
	return result, err
}

// PruneSelected removes expired, older, and retired records in the selected
// logical kinds. Without a kind filter it also collects orphaned content.
func (store *Store) PruneSelected(now time.Time, options storage.PruneOptions) (storage.PruneResult, error) {
	var result storage.PruneResult
	err := store.locked(func() error {
		var err error
		result, err = store.pruneLocked(now, options)
		return err
	})
	return result, err
}

// ExpireRecord makes a record expire no later than at. Unlike DeleteRecord it
// needs no maintenance lease: expired records are already pruned while runs
// are active, and expiring never makes a record live again.
func (store *Store) ExpireRecord(kind, id string, at time.Time) error {
	if !validKind(kind) || !validRecordID(kind, id) || at.IsZero() {
		return storage.ErrInvalidID
	}
	return store.locked(func() error {
		record, err := store.record(kind, id)
		if errors.Is(err, os.ErrNotExist) {
			return storage.ErrNotFound
		} else if err != nil {
			return err
		}
		at = at.UTC()
		// Keep the record valid: expiry must follow creation.
		if !at.After(record.Created) {
			at = record.Created.Add(time.Nanosecond)
		}
		if !record.Expires.IsZero() && !record.Expires.After(at) {
			return nil
		}
		record.Expires = at
		encoded, err := json.Marshal(record)
		if err != nil {
			return err
		}
		file, name, err := store.temporary()
		if err != nil {
			return err
		}
		_, writeErr := file.Write(encoded)
		if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
			return errors.Join(err, store.root.Remove(name))
		}
		if err := store.publish(name, filepath.Join("records", kind, id+".json")); err != nil {
			return errors.Join(err, store.root.Remove(name))
		}
		return nil
	})
}

func (store *Store) DeleteRecord(kind, id string) (bool, error) {
	if !validKind(kind) || !validRecordID(kind, id) {
		return false, storage.ErrInvalidID
	}
	release, err := store.AcquireMaintenanceLease()
	if err != nil {
		return false, err
	}
	removed := false
	err = store.locked(func() error {
		if _, err := store.record(kind, id); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if err := store.root.Remove(filepath.Join("records", kind, id+".json")); err != nil {
			return err
		}
		removed = true
		if err := store.syncDirectory(filepath.Join("records", kind)); err != nil {
			return err
		}
		_, err := store.pruneLocked(store.now(), storage.PruneOptions{})
		return err
	})
	err = errors.Join(err, release())
	if removed && err != nil {
		err = fmt.Errorf("record %s/%s was removed but cleanup did not complete: %w", kind, id, err)
	}
	return removed, err
}

// AcquireRunLease protects the store for the entire lifetime of a run.
func (store *Store) AcquireRunLease() (func() error, error) {
	return store.acquireActivityLease(true)
}

// AcquireMaintenanceLease excludes active runs and other destructive
// maintenance. It does not wait; callers can ask the user to retry.
func (store *Store) AcquireMaintenanceLease() (func() error, error) {
	return store.acquireActivityLease(false)
}

func (store *Store) acquireActivityLease(run bool) (func() error, error) {
	file, err := store.open("activity.lock", os.O_RDWR|os.O_CREATE, false)
	if errors.Is(err, os.ErrNotExist) {
		file, err = store.root.OpenFile("activity.lock", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, os.ErrExist) {
			file, err = store.open("activity.lock", os.O_RDWR, false)
		}
	}
	if err != nil {
		return nil, err
	}
	if err := privatefs.Check(file, false); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	var acquired bool
	if run {
		acquired, err = filelock.Shared(file)
	} else {
		acquired, err = filelock.Try(file)
	}
	if err != nil || !acquired {
		closeErr := file.Close()
		if err != nil {
			return nil, errors.Join(err, closeErr)
		}
		if run {
			return nil, errors.Join(ErrMaintenanceInProgress, closeErr)
		}
		return nil, errors.Join(ErrActiveRuns, closeErr)
	}
	return file.Close, nil
}

func (store *Store) recordFilesLocked(withSize bool) ([]recordFile, error) {
	kinds, err := store.entries("records")
	if err != nil {
		return nil, err
	}
	var records []recordFile
	for _, kind := range kinds {
		if !validKind(kind.Name()) {
			return nil, fmt.Errorf("unexpected storage namespace %q", kind.Name())
		}
		entries, err := store.entries(filepath.Join("records", kind.Name()))
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			id := strings.TrimSuffix(entry.Name(), ".json")
			record, err := store.record(kind.Name(), id)
			if err != nil {
				return nil, err
			}
			name := filepath.Join("records", kind.Name(), record.ID+".json")
			var size int64
			if withSize {
				file, err := store.open(name, os.O_RDONLY, false)
				if err != nil {
					return nil, err
				}
				info, statErr := file.Stat()
				closeErr := file.Close()
				if err := errors.Join(statErr, closeErr); err != nil {
					return nil, err
				}
				size = info.Size()
			}
			records = append(records, recordFile{record: record, name: name, size: size})
		}
	}
	return records, nil
}

func (store *Store) blobSize(digest string) (int64, error) {
	file, err := store.openBlob(digest)
	if err != nil {
		return 0, err
	}
	info, statErr := file.Stat()
	closeErr := file.Close()
	if err := errors.Join(statErr, closeErr); err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func (store *Store) blobSizesLocked() (map[string]int64, error) {
	shards, err := store.entries("blobs")
	if err != nil {
		return nil, err
	}
	sizes := make(map[string]int64)
	for _, shard := range shards {
		if len(shard.Name()) != 2 || !validHex(shard.Name(), 2) {
			return nil, fmt.Errorf("unexpected blob shard %q", shard.Name())
		}
		name := filepath.Join("blobs", shard.Name())
		children, err := store.entries(name)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			if len(child.Name()) != 62 || !validHex(child.Name(), 62) {
				return nil, fmt.Errorf("unexpected blob name %q", child.Name())
			}
			digest := shard.Name() + child.Name()
			size, err := store.blobSize(digest)
			if err != nil {
				return nil, err
			}
			sizes[digest] = size
		}
	}
	return sizes, nil
}

func (store *Store) temporaryStatsLocked() (int, int64, error) {
	entries, err := store.entries("tmp")
	if err != nil {
		return 0, 0, err
	}
	var total int64
	for _, entry := range entries {
		file, err := store.open(filepath.Join("tmp", entry.Name()), os.O_RDONLY, false)
		if err != nil {
			return 0, 0, err
		}
		info, statErr := file.Stat()
		closeErr := file.Close()
		if err := errors.Join(statErr, closeErr); err != nil {
			return 0, 0, err
		}
		total += info.Size()
	}
	return len(entries), total, nil
}

func (store *Store) abandonedTemporaryStatsLocked(now time.Time) (int, int64, error) {
	entries, err := store.entries("tmp")
	if err != nil {
		return 0, 0, err
	}
	var count int
	var total int64
	for _, entry := range entries {
		file, err := store.open(filepath.Join("tmp", entry.Name()), os.O_RDWR, false)
		if err != nil {
			return 0, 0, err
		}
		info, statErr := file.Stat()
		acquired, leaseErr := filelock.Try(file)
		closeErr := file.Close()
		if err := errors.Join(statErr, leaseErr, closeErr); err != nil {
			return 0, 0, err
		}
		if acquired && !info.ModTime().Add(abandonedAfter).After(now) {
			count++
			total += info.Size()
		}
	}
	return count, total, nil
}

func (store *Store) pruneLocked(now time.Time, options storage.PruneOptions) (storage.PruneResult, error) {
	result := storage.PruneResult{
		DryRun:        options.DryRun,
		RecordsByKind: make(map[string]int),
	}
	selectedKinds := make(map[string]bool)
	for _, kind := range options.Kinds {
		switch kind {
		case "log", "run", "artifact", "cache", "pages":
			selectedKinds[kind] = true
		default:
			return result, fmt.Errorf("unknown storage kind %q", kind)
		}
	}
	allKinds := len(selectedKinds) == 0
	retired := make(map[[2]string]bool)
	for kind, ids := range options.Retired {
		for _, id := range ids {
			if !validKind(kind) || !validRecordID(kind, id) {
				return result, storage.ErrInvalidID
			}
			retired[[2]string{kind, id}] = true
		}
	}
	records, err := store.recordFilesLocked(false)
	if err != nil {
		return result, err
	}
	totalRefs := make(map[string]int)
	selectedRefs := make(map[string]int)
	selected := make([]pruneCandidate, 0)
	retained := make(map[string]bool)
	var retainedLogs [][]byte
	for _, item := range records {
		record := item.record
		if options.DryRun {
			totalRefs[record.Blob]++
		}
		kind := logicalKind(record.Kind)
		expired := !record.Expires.IsZero() && !now.Before(record.Expires)
		isRetired := retired[[2]string{record.Kind, record.ID}]
		older := !record.Retain && !options.Before.IsZero() && record.Created.Before(options.Before)
		if (!allKinds && !selectedKinds[kind]) || (!expired && !isRetired && !older) {
			if !options.DryRun {
				retained[record.Blob] = true
				if record.Kind == "logs" && (allKinds || selectedKinds["log"]) {
					retainedLogs = append(retainedLogs, []byte(record.ID))
				}
			}
			continue
		}
		if options.DryRun || !allKinds {
			selectedRefs[record.Blob]++
		}
		candidate := pruneCandidate{recordFile: item, expired: expired, retired: isRetired}
		if options.DryRun {
			countPrunedRecord(&result, candidate)
		}
		selected = append(selected, candidate)
	}

	if options.DryRun {
		sizes, err := store.blobSizesLocked()
		if err != nil {
			return result, err
		}
		for digest, size := range sizes {
			if selectedRefs[digest] == totalRefs[digest] && (allKinds || selectedRefs[digest] > 0) {
				result.EstimatedReclaimableBytes += size
			}
		}
		if allKinds {
			result.TemporaryFiles, result.TemporaryBytes, err = store.abandonedTemporaryStatsLocked(now)
		}
		return result, err
	}

	directories := make(map[string]bool)
	var removeErrors []error
	for _, item := range selected {
		if err := store.root.Remove(item.name); err != nil {
			removeErrors = append(removeErrors, fmt.Errorf("remove record %s: %w", item.name, err))
			continue
		}
		directories[filepath.Dir(item.name)] = true
		countPrunedRecord(&result, item)
	}
	for directory := range directories {
		if err := store.syncDirectory(directory); err != nil {
			removeErrors = append(removeErrors, fmt.Errorf("sync record directory %s: %w", directory, err))
		}
	}
	if len(removeErrors) > 0 {
		return result, fmt.Errorf("prune removed %d record(s) before failing: %w",
			result.ExpiredRecords+result.OlderRecords+result.RetiredRecords, errors.Join(removeErrors...))
	}
	if allKinds || selectedKinds["log"] {
		// The log index is derived. A failed sync leaves it stale and the next
		// prefix lookup rebuilds it or reports the problem.
		_ = store.syncLogIndexLocked(retainedLogs)
	}
	if allKinds {
		selectedRefs = nil
	}
	if err := store.collectLocked(now, retained, selectedRefs, &result); err != nil {
		return result, fmt.Errorf("prune removed records and reclaimed %d blob byte(s) before failing: %w",
			result.ReclaimedBlobBytes, err)
	}
	return result, nil
}

func countPrunedRecord(result *storage.PruneResult, item pruneCandidate) {
	result.RecordsByKind[logicalKind(item.record.Kind)]++
	switch {
	case item.expired:
		result.ExpiredRecords++
	case item.retired:
		result.RetiredRecords++
	default:
		result.OlderRecords++
	}
}

func (store *Store) collectLocked(now time.Time, retained map[string]bool, selected map[string]int, result *storage.PruneResult) error {
	shards, err := store.entries("blobs")
	if err != nil {
		return err
	}
	for _, shard := range shards {
		if len(shard.Name()) != 2 || !validHex(shard.Name(), 2) {
			return fmt.Errorf("unexpected blob shard %q", shard.Name())
		}
		name := filepath.Join("blobs", shard.Name())
		children, err := store.entries(name)
		if err != nil {
			return err
		}
		removedInShard := false
		for _, child := range children {
			if len(child.Name()) != 62 || !validHex(child.Name(), 62) {
				return fmt.Errorf("unexpected blob name %q", child.Name())
			}
			blob := shard.Name() + child.Name()
			if selected != nil && selected[blob] == 0 {
				continue
			}
			removed, size, err := store.pruneBlobWithStats(filepath.Join(name, child.Name()), retained[blob])
			if err != nil {
				return err
			}
			if removed {
				removedInShard = true
				result.ReclaimedBlobs++
				result.ReclaimedBlobBytes += size
			}
		}
		if removedInShard {
			if err := store.syncDirectory(name); err != nil {
				return err
			}
		} else if selected != nil {
			continue
		}
		children, err = store.entries(name)
		if err != nil {
			return err
		}
		if len(children) == 0 {
			if err := store.root.Remove(name); err != nil {
				return err
			}
			if err := store.syncDirectory("blobs"); err != nil {
				return err
			}
		}
	}

	if selected != nil {
		return nil
	}
	staged, err := store.entries("tmp")
	if err != nil {
		return err
	}
	for _, entry := range staged {
		name := filepath.Join("tmp", entry.Name())
		file, err := store.open(name, os.O_RDWR, false)
		if err != nil {
			return err
		}
		info, statErr := file.Stat()
		acquired, leaseErr := filelock.Try(file)
		closeErr := file.Close()
		if err := errors.Join(statErr, leaseErr, closeErr); err != nil {
			return err
		}
		if acquired && !info.ModTime().Add(abandonedAfter).After(now) {
			if err := store.root.Remove(name); err != nil {
				return err
			}
			result.RemovedTemporaryFiles++
		}
	}
	return nil
}

func (store *Store) syncDirectory(name string) error {
	directory, err := store.open(name, os.O_RDONLY, true)
	if err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		err = directory.Sync()
	}
	return errors.Join(err, directory.Close())
}
