package local

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/azinke/nodra/internal/privatefs"
	"github.com/azinke/nodra/pkg/storage"
	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
)

// The log index is a derived, versioned cache of log record IDs that lets
// short prefixes seek instead of listing every log. Record files remain
// authoritative. After each index update, the store lock holder sets the
// records/logs modification time to a unique sentinel in the past and records
// it in the index. Any other change to the directory (for example by an older
// nod version) sets a current modification time, so a single stat detects a
// stale index on any timestamp resolution, and the index is rebuilt.
const logIndexName = "log-index-v1.db"

// Sentinels step by two seconds from 1990 so filesystems with coarse
// timestamps (FAT, HFS+) represent them exactly; they never reach real time.
var sentinelEpoch = time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)

const sentinelPeriod = 1 << 26

var (
	logIndexBucket        = []byte("logs-v1")
	logIndexMetaBucket    = []byte("meta-v1")
	logIndexStampKey      = []byte("records-logs-mtime")
	logIndexSequenceKey   = []byte("sentinel-sequence")
	errLogIndexIncomplete = errors.New("log index initialization interrupted")
)

func corruptLogIndex(err error) bool {
	return errors.Is(err, bolterrors.ErrInvalid) || errors.Is(err, bolterrors.ErrChecksum) ||
		errors.Is(err, bolterrors.ErrVersionMismatch) || errors.Is(err, errLogIndexIncomplete)
}

// Index handles exist only under the store lock, never for the lifetime of a
// pager or a run. Read-only opens do not load the database freelist. The index
// is derived, so a writable open replaces an unreadable database; unsafe paths
// and permissions are still reported.
func (store *Store) withLogIndexLocked(readOnly bool, operation func(*bolt.DB) error) error {
	db, err := store.openLogIndexLocked(readOnly)
	if !readOnly && corruptLogIndex(err) {
		if removeErr := store.root.Remove(logIndexName); removeErr != nil {
			return errors.Join(fmt.Errorf("open log index: %w", err), removeErr)
		}
		db, err = store.openLogIndexLocked(false)
	}
	if err != nil {
		if corruptLogIndex(err) {
			return fmt.Errorf("open log index: %w: %w", errLogIndexIncomplete, err)
		}
		return fmt.Errorf("open log index: %w", err)
	}
	return errors.Join(operation(db), db.Close())
}

func (store *Store) openLogIndexLocked(readOnly bool) (*bolt.DB, error) {
	return bolt.Open(filepath.Join(store.path, logIndexName), 0600, &bolt.Options{
		ReadOnly: readOnly,
		OpenFile: func(_ string, flags int, _ os.FileMode) (*os.File, error) {
			file, err := store.open(logIndexName, flags, false)
			if !readOnly && errors.Is(err, os.ErrNotExist) {
				file, err = store.root.OpenFile(logIndexName, flags|os.O_EXCL, 0600)
				if err == nil {
					if checkErr := privatefs.Check(file, false); checkErr != nil {
						return nil, errors.Join(checkErr, file.Close())
					}
				}
			}
			if err == nil && readOnly {
				info, statErr := file.Stat()
				if statErr != nil {
					return nil, errors.Join(statErr, file.Close())
				}
				if info.Size() == 0 {
					if err := file.Close(); err != nil {
						return nil, err
					}
					return nil, errLogIndexIncomplete
				}
			}
			return file, err
		},
	})
}

func encodeStamp(modified time.Time) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(modified.UnixNano()))
}

// logRecordsStamp identifies the current state of records/logs.
func (store *Store) logRecordsStamp() ([]byte, error) {
	info, err := store.root.Lstat(filepath.Join("records", "logs"))
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("log records must be a real directory")
	}
	return encodeStamp(info.ModTime()), nil
}

func logIndexCurrent(tx *bolt.Tx, stamp []byte) bool {
	meta := tx.Bucket(logIndexMetaBucket)
	return tx.Bucket(logIndexBucket) != nil && meta != nil && bytes.Equal(meta.Get(logIndexStampKey), stamp)
}

// setLogRecordsSentinel returns the stamp to record, or nil when the sentinel
// could not be stored exactly (an unsupported or busy filesystem, or a missing
// directory). An unstamped index stays correct by rebuilding on lookup.
func (store *Store) setLogRecordsSentinel(sentinel time.Time) []byte {
	name := filepath.Join("records", "logs")
	info, err := store.root.Lstat(name)
	if err != nil || !info.IsDir() {
		return nil
	}
	if os.Chtimes(filepath.Join(store.path, name), sentinel, sentinel) != nil || store.syncDirectory(name) != nil {
		return nil
	}
	stamp, err := store.logRecordsStamp()
	if err != nil || !bytes.Equal(stamp, encodeStamp(sentinel)) {
		return nil
	}
	return stamp
}

// stampLogIndexLocked runs after the index contents reflect records/logs. A
// crash between steps leaves a stamp that no longer matches, never a stale
// index that appears current.
func (store *Store) stampLogIndexLocked(db *bolt.DB) error {
	var sequence uint64
	if err := db.View(func(tx *bolt.Tx) error {
		if meta := tx.Bucket(logIndexMetaBucket); meta != nil && len(meta.Get(logIndexSequenceKey)) == 8 {
			sequence = binary.BigEndian.Uint64(meta.Get(logIndexSequenceKey))
		}
		return nil
	}); err != nil {
		return err
	}
	sequence++
	sentinel := sentinelEpoch.Add(time.Duration(sequence%sentinelPeriod) * 2 * time.Second)
	stamp := store.setLogRecordsSentinel(sentinel)
	return db.Update(func(tx *bolt.Tx) error {
		meta, err := tx.CreateBucketIfNotExists(logIndexMetaBucket)
		if err != nil {
			return err
		}
		if err := meta.Put(logIndexSequenceKey, binary.BigEndian.AppendUint64(nil, sequence)); err != nil {
			return err
		}
		if stamp == nil {
			return meta.Delete(logIndexStampKey)
		}
		return meta.Put(logIndexStampKey, stamp)
	})
}

func replaceLogIndex(tx *bolt.Tx, ids [][]byte) error {
	if err := tx.DeleteBucket(logIndexBucket); err != nil && !errors.Is(err, bolterrors.ErrBucketNotFound) {
		return err
	}
	bucket, err := tx.CreateBucket(logIndexBucket)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := bucket.Put(id, nil); err != nil {
			return err
		}
	}
	return nil
}

// rebuildLogIndexLocked lists record names without parsing them; lookups
// validate the matching records. The transaction makes rebuilds atomic.
func (store *Store) rebuildLogIndexLocked(tx *bolt.Tx) error {
	entries, err := store.entries(filepath.Join("records", "logs"))
	if err != nil {
		return err
	}
	ids := make([][]byte, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if len(name) < 2 || !validHex(name[:2], 2) {
			continue
		}
		if len(name) != 69 || filepath.Ext(name) != ".json" || !validRecordID("logs", name[:64]) {
			return fmt.Errorf("unexpected log record %q", name)
		}
		ids = append(ids, []byte(name[:64]))
	}
	return replaceLogIndex(tx, ids)
}

// ensureLogIndexLocked rebuilds the index unless it reflects records/logs.
func (store *Store) ensureLogIndexLocked(db *bolt.DB) error {
	stamp, err := store.logRecordsStamp()
	if err != nil {
		return err
	}
	current := false
	if err := db.View(func(tx *bolt.Tx) error {
		current = logIndexCurrent(tx, stamp)
		return nil
	}); err != nil || current {
		return err
	}
	if err := db.Update(store.rebuildLogIndexLocked); err != nil {
		return err
	}
	// Persist the index's directory entry before any record relies on it.
	if err := store.syncDirectory("."); err != nil {
		return err
	}
	return store.stampLogIndexLocked(db)
}

// indexLogLocked adds id before its record is published, so an interrupted
// publication leaves only a harmless missing candidate.
func (store *Store) indexLogLocked(id string) error {
	return store.withLogIndexLocked(false, func(db *bolt.DB) error {
		if err := store.ensureLogIndexLocked(db); err != nil {
			return err
		}
		return db.Update(func(tx *bolt.Tx) error {
			return tx.Bucket(logIndexBucket).Put([]byte(id), nil)
		})
	})
}

// restampLogIndexLocked records the directory state after publishing a log
// indexed by indexLogLocked under the same store lock.
func (store *Store) restampLogIndexLocked() error {
	return store.withLogIndexLocked(false, store.stampLogIndexLocked)
}

func (store *Store) lookupLogLocked(prefix string, now time.Time) (record storage.Record, err error) {
	lookup := func(tx *bolt.Tx) error {
		cursor := tx.Bucket(logIndexBucket).Cursor()
		var matches []string
		keyPrefix := []byte(prefix)
		for id, _ := cursor.Seek(keyPrefix); id != nil && bytes.HasPrefix(id, keyPrefix); id, _ = cursor.Next() {
			candidate, err := store.record("logs", string(id))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !candidate.Expires.IsZero() && !now.Before(candidate.Expires) {
				continue
			}
			matches = append(matches, candidate.ID)
			record = candidate
		}
		if len(matches) > 1 {
			return &storage.AmbiguousIDError{IDs: matches}
		}
		if len(matches) == 0 {
			return storage.ErrNotFound
		}
		return nil
	}
	stamp, err := store.logRecordsStamp()
	if err != nil {
		return record, err
	}
	stale := false
	err = store.withLogIndexLocked(true, func(db *bolt.DB) error {
		return db.View(func(tx *bolt.Tx) error {
			if !logIndexCurrent(tx, stamp) {
				stale = true
				return nil
			}
			return lookup(tx)
		})
	})
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errLogIndexIncomplete) {
		stale = true
	} else if err != nil || !stale {
		return record, err
	}
	err = store.withLogIndexLocked(false, func(db *bolt.DB) error {
		if err := store.ensureLogIndexLocked(db); err != nil {
			return err
		}
		return db.View(lookup)
	})
	return record, err
}

// syncLogIndexLocked replaces an existing index with the retained log IDs
// collected by pruning, which already lists every record.
func (store *Store) syncLogIndexLocked(retained [][]byte) error {
	if _, err := store.root.Lstat(logIndexName); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return store.withLogIndexLocked(false, func(db *bolt.DB) error {
		if err := db.Update(func(tx *bolt.Tx) error { return replaceLogIndex(tx, retained) }); err != nil {
			return err
		}
		return store.stampLogIndexLocked(db)
	})
}
