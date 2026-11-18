// Package local implements a private, streaming SHA-256 content-addressed store.
package local

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/filelock"
	"github.com/azinke/nodra/internal/privatefs"
	"github.com/azinke/nodra/pkg/storage"
)

const abandonedAfter = 30 * 24 * time.Hour
const maxRecordBytes = 64 * 1024

type Store struct {
	root *os.Root
	path string
	now  func() time.Time
}

type writer struct {
	store *Store
	file  *os.File
	name  string
	done  bool
}

func Open(root string) (*Store, error) {
	if !filepath.IsAbs(root) || filepath.Dir(root) == root {
		return nil, fmt.Errorf("storage root must be absolute and not the filesystem root")
	}
	path := filepath.Join(root, "store")
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, fmt.Errorf("create storage: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("storage must be a real private directory")
	}
	directory, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	store := &Store{root: directory, path: path, now: time.Now}
	for _, name := range []string{".", "blobs", "records", "tmp"} {
		if err := store.directory(name); err != nil {
			return nil, errors.Join(err, directory.Close())
		}
	}
	if err := store.locked(store.migrateFlatBlobs); err != nil {
		return nil, errors.Join(fmt.Errorf("migrate blob layout: %w", err), directory.Close())
	}
	return store, nil
}

// migrateFlatBlobs moves blobs written by the earlier blobs/<digest> layout into
// their blobs/<digest[:2]>/<digest[2:]> shard. Records address blobs by digest,
// so they remain valid without rewriting.
func (store *Store) migrateFlatBlobs() error {
	entries, err := store.entries("blobs")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		digest := entry.Name()
		if len(digest) != sha256.Size*2 || !validHex(digest, sha256.Size*2) {
			continue
		}
		flat := filepath.Join("blobs", digest)
		file, err := store.open(flat, os.O_RDONLY, false)
		if err != nil {
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
		name := blobPath(digest)
		if err := store.directory(filepath.Dir(name)); err != nil {
			return err
		}
		existing, err := store.openBlob(digest)
		if err == nil {
			actual, hashErr := hashFile(existing)
			if err := errors.Join(hashErr, existing.Close()); err != nil {
				return err
			}
			if actual == digest {
				if err := store.root.Remove(flat); err != nil {
					return err
				}
				continue
			}
			// Prefer a valid legacy copy over the corrupt sharded one.
			legacy, err := store.open(flat, os.O_RDONLY, false)
			if err != nil {
				return err
			}
			actual, hashErr = hashFile(legacy)
			if err := errors.Join(hashErr, legacy.Close()); err != nil {
				return err
			}
			if actual != digest {
				// Neither copy is recoverable; Read reports the corrupt shard.
				if err := store.root.Remove(flat); err != nil {
					return err
				}
				continue
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := store.publish(flat, name); err != nil {
			return err
		}
	}
	return nil
}

func (store *Store) Close() error { return store.root.Close() }

// Now is the clock used for publication expiry and replay.
func (store *Store) Now() time.Time { return store.now() }

func (store *Store) publish(oldName, newName string) error {
	if err := os.Rename(filepath.Join(store.path, oldName), filepath.Join(store.path, newName)); err != nil {
		return err
	}
	// Windows does not support syncing directory handles through os.File.Sync.
	for _, name := range []string{filepath.Dir(oldName), filepath.Dir(newName)} {
		directory, err := store.open(name, os.O_RDONLY, true)
		if err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			err = directory.Sync()
		}
		if err := errors.Join(err, directory.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (store *Store) directory(name string) error {
	if name != "." {
		if err := store.root.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	file, err := store.open(name, os.O_RDONLY, true)
	if err != nil {
		return err
	}
	return file.Close()
}

func (store *Store) open(name string, flags int, directory bool) (*os.File, error) {
	info, err := store.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("storage path %s must not be a symlink", name)
	}
	file, err := store.root.OpenFile(name, flags, 0600)
	if err != nil {
		return nil, err
	}
	if err := privatefs.Check(file, directory); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

func blobPath(digest string) string {
	return filepath.Join("blobs", digest[:2], digest[2:])
}

func (store *Store) openBlob(digest string) (*os.File, error) {
	name := blobPath(digest)
	shard, err := store.open(filepath.Dir(name), os.O_RDONLY, true)
	if err != nil {
		return nil, err
	}
	if err := shard.Close(); err != nil {
		return nil, err
	}
	return store.open(name, os.O_RDONLY, false)
}

func validHex(value string, minimum int) bool {
	if len(value) < minimum || len(value) > sha256.Size*2 {
		return false
	}
	for _, char := range value {
		if !(char >= '0' && char <= '9' || char >= 'a' && char <= 'f') {
			return false
		}
	}
	return true
}

func validKind(kind string) bool {
	if kind == "" || len(kind) > 32 {
		return false
	}
	for _, char := range kind {
		if char < 'a' || char > 'z' {
			return false
		}
	}
	return true
}

func validRecordID(kind, id string) bool {
	return validHex(id, 64) || kind == "runs" && len(id) == 32 && validHex(id, 32)
}

func (store *Store) locked(operation func() error) (err error) {
	unlock, err := filelock.Acquire(store.path, ".lock")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	return operation()
}

func (store *Store) temporary() (*os.File, string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, "", err
	}
	name := filepath.Join("tmp", hex.EncodeToString(random[:]))
	file, err := store.root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, "", err
	}
	if err := privatefs.Check(file, false); err != nil {
		return nil, "", errors.Join(err, file.Close(), store.root.Remove(name))
	}
	return file, name, nil
}

func (store *Store) NewWriter() (storage.Writer, error) {
	var staged storage.Writer
	err := store.locked(func() error {
		file, name, err := store.temporary()
		if err != nil {
			return err
		}
		acquired, err := filelock.Try(file)
		if err == nil && !acquired {
			err = fmt.Errorf("staged blob is already leased")
		}
		if err != nil {
			return errors.Join(err, file.Close(), store.root.Remove(name))
		}
		staged = &writer{store: store, file: file, name: name}
		return nil
	})
	return staged, err
}

func (writer *writer) Write(data []byte) (int, error) {
	if writer.done {
		return 0, os.ErrClosed
	}
	return writer.file.Write(data)
}

func (writer *writer) Close() error {
	if writer.done {
		return nil
	}
	return writer.store.locked(writer.discard)
}

func (writer *writer) discard() error {
	writer.done = true
	return errors.Join(writer.file.Close(), writer.store.root.Remove(writer.name))
}

func validateRecord(record storage.Record) error {
	if record.Version != 1 || !validKind(record.Kind) || !validRecordID(record.Kind, record.ID) ||
		record.Created.IsZero() || !record.Expires.IsZero() && !record.Expires.After(record.Created) ||
		len(record.Revision) > 128 ||
		len(record.Metadata) > maxRecordBytes/2 || len(record.Metadata) > 0 && !json.Valid(record.Metadata) {
		return fmt.Errorf("invalid storage record")
	}
	return nil
}

func (writer *writer) Commit(record storage.Record) (storage.Record, error) {
	return writer.commit(record, createRecord, time.Time{})
}

// Update publishes a replacement blob without exposing an unretained interval.
// Readers already replaying the old blob keep their leases until replay ends.
func (store *Store) Update(record storage.Record, source io.Reader) (result storage.Record, err error) {
	return store.replace(record, time.Time{}, source, updateRecord)
}

// ReplaceExpired conditionally replaces one expired record without
// pruning any other records. A changed or pruned record returns ErrConflict.
func (store *Store) ReplaceExpired(record storage.Record, expiry time.Time, source io.Reader) (result storage.Record, err error) {
	if expiry.IsZero() {
		return result, errors.New("invalid expired record replacement")
	}
	return store.replace(record, expiry.UTC(), source, replaceExpiredRecord)
}

func (store *Store) replace(record storage.Record, expiry time.Time, source io.Reader, mode recordWriteMode) (result storage.Record, err error) {
	if source == nil {
		return result, errors.New("record replacement requires a source")
	}
	staged, err := store.NewWriter()
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, staged.Close()) }()
	if _, err := io.Copy(staged, source); err != nil {
		return result, err
	}
	return staged.(*writer).commit(record, mode, expiry)
}

type recordWriteMode uint8

const (
	createRecord recordWriteMode = iota
	updateRecord
	replaceExpiredRecord
)

func (writer *writer) commit(record storage.Record, mode recordWriteMode, expiry time.Time) (storage.Record, error) {
	if writer.done {
		return storage.Record{}, os.ErrClosed
	}
	if err := validateRecord(record); err != nil {
		return storage.Record{}, err
	}
	store := writer.store
	err := store.locked(func() error {
		if err := store.directory(filepath.Join("records", record.Kind)); err != nil {
			return err
		}
		recordPath := filepath.Join("records", record.Kind, record.ID+".json")
		var oldExpiry time.Time
		if mode == replaceExpiredRecord {
			previous, err := store.record(record.Kind, record.ID)
			if errors.Is(err, os.ErrNotExist) {
				return storage.ErrConflict
			}
			if err != nil {
				return err
			}
			if previous.Blob != record.Blob || previous.Revision != record.Revision {
				return storage.ErrConflict
			}
			now := store.now().UTC()
			if previous.Expires.IsZero() || now.Before(previous.Expires) {
				return storage.ErrConflict
			}
			if !expiry.After(now) {
				return storage.ErrExpired
			}
			oldExpiry = previous.Expires
			record = previous
			record.Created, record.Expires = now, expiry
		} else if mode == updateRecord {
			previous, err := store.record(record.Kind, record.ID)
			if errors.Is(err, os.ErrNotExist) {
				return storage.ErrNotFound
			}
			if err != nil {
				return err
			}
			if !previous.Expires.IsZero() && !store.now().Before(previous.Expires) {
				return storage.ErrExpired
			}
			if previous.Blob != record.Blob || previous.Revision != record.Revision {
				return storage.ErrConflict
			}
			record.Created, record.Expires = previous.Created, previous.Expires
		} else if _, err := store.root.Lstat(recordPath); !errors.Is(err, os.ErrNotExist) {
			if err == nil {
				err = fmt.Errorf("record %s already exists: %w", record.ID, storage.ErrConflict)
			}
			return err
		}
		var revision [32]byte
		if _, err := rand.Read(revision[:]); err != nil {
			return err
		}
		record.Revision = hex.EncodeToString(revision[:])
		if err := writer.file.Sync(); err != nil {
			return err
		}
		digest, err := hashFile(writer.file)
		if err != nil {
			return err
		}
		record.Blob = digest
		name := blobPath(digest)
		existing, err := store.openBlob(digest)
		if err == nil {
			actual, hashErr := hashFile(existing)
			closeErr := existing.Close()
			if hashErr != nil || closeErr != nil {
				return errors.Join(hashErr, closeErr)
			}
			if actual != digest {
				return fmt.Errorf("corrupt existing blob %s", digest)
			}
			if err := writer.discard(); err != nil {
				return err
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if err := store.directory(filepath.Dir(name)); err != nil {
				return err
			}
			// Persist the shard's directory entry before publishing into it.
			directory, err := store.open("blobs", os.O_RDONLY, true)
			if err != nil {
				return err
			}
			if runtime.GOOS != "windows" {
				err = directory.Sync()
			}
			if err := errors.Join(err, directory.Close()); err != nil {
				return err
			}
			if err := writer.file.Close(); err != nil {
				return err
			}
			// Publication and pruning share the lock; no reader can observe staging.
			if err := store.publish(writer.name, name); err != nil {
				writer.done = true
				return errors.Join(err, store.root.Remove(writer.name))
			}
			writer.done = true
		} else {
			return err
		}
		encoded, err := json.Marshal(record)
		if err != nil {
			return err
		}
		file, name, err := store.temporary()
		if err != nil {
			return err
		}
		_, writeErr := file.Write(encoded)
		err = errors.Join(writeErr, file.Sync(), file.Close())
		if err == nil {
			now := store.now()
			if !record.Expires.IsZero() && !now.Before(record.Expires) {
				err = storage.ErrExpired
			} else if mode == replaceExpiredRecord && now.Before(oldExpiry) {
				err = storage.ErrConflict
			}
			if err == nil {
				err = store.publish(name, recordPath)
			}
		}
		if err != nil {
			return errors.Join(err, store.root.Remove(name))
		}
		return nil
	})
	return record, err
}

func hashFile(file *os.File) (string, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (store *Store) entries(name string) ([]os.DirEntry, error) {
	directory, err := store.open(name, os.O_RDONLY, true)
	if err != nil {
		return nil, err
	}
	entries, err := directory.ReadDir(-1)
	return entries, errors.Join(err, directory.Close())
}

func (store *Store) record(kind, id string) (storage.Record, error) {
	if !validKind(kind) || !validRecordID(kind, id) {
		return storage.Record{}, fmt.Errorf("invalid stored record identity")
	}
	file, err := store.open(filepath.Join("records", kind, id+".json"), os.O_RDONLY, false)
	if err != nil {
		return storage.Record{}, err
	}
	data, err := io.ReadAll(io.LimitReader(file, maxRecordBytes+1))
	err = errors.Join(err, file.Close())
	if err != nil {
		return storage.Record{}, err
	}
	var record storage.Record
	if len(data) > maxRecordBytes {
		return record, fmt.Errorf("oversized storage record")
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, fmt.Errorf("corrupt storage record: %w", err)
	}
	if err := validateRecord(record); err != nil {
		return record, err
	}
	if record.Kind != kind || record.ID != id || !validHex(record.Blob, 64) {
		return record, fmt.Errorf("storage record identity mismatch")
	}
	return record, nil
}

// List returns unexpired records of kind, newest first, breaking creation-time
// ties by ascending ID. A missing kind directory yields an empty result.
func (store *Store) List(kind string, now time.Time) ([]storage.Record, error) {
	if !validKind(kind) {
		return nil, storage.ErrInvalidID
	}
	var records []storage.Record
	err := store.locked(func() error {
		entries, err := store.entries(filepath.Join("records", kind))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			record, err := store.record(kind, strings.TrimSuffix(entry.Name(), ".json"))
			if err != nil {
				return err
			}
			if !record.Expires.IsZero() && !now.Before(record.Expires) {
				continue
			}
			records = append(records, record)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].Created.Equal(records[j].Created) {
			return records[i].ID < records[j].ID
		}
		return records[i].Created.After(records[j].Created)
	})
	return records, nil
}

func (store *Store) Lookup(kind, prefix string, now time.Time) (record storage.Record, err error) {
	if !validKind(kind) || !validHex(prefix, 2) {
		return record, storage.ErrInvalidID
	}
	err = store.locked(func() error {
		if len(prefix) == sha256.Size*2 {
			directory, err := store.open(filepath.Join("records", kind), os.O_RDONLY, true)
			if errors.Is(err, os.ErrNotExist) {
				return storage.ErrNotFound
			}
			if err != nil {
				return err
			}
			if err := directory.Close(); err != nil {
				return err
			}
			record, err = store.record(kind, prefix)
			if errors.Is(err, os.ErrNotExist) {
				return storage.ErrNotFound
			}
			if err != nil {
				return err
			}
			if !record.Expires.IsZero() && !now.Before(record.Expires) {
				return storage.ErrNotFound
			}
			return nil
		}
		entries, err := store.entries(filepath.Join("records", kind))
		if errors.Is(err, os.ErrNotExist) {
			return storage.ErrNotFound
		}
		if err != nil {
			return err
		}
		found := false
		var matches []string
		for _, entry := range entries {
			id := strings.TrimSuffix(entry.Name(), ".json")
			if !strings.HasPrefix(id, prefix) {
				continue
			}
			candidate, err := store.record(kind, id)
			if err != nil {
				return err
			}
			if !candidate.Expires.IsZero() && !now.Before(candidate.Expires) {
				continue
			}
			matches = append(matches, candidate.ID)
			record, found = candidate, true
		}
		if len(matches) > 1 {
			sort.Strings(matches)
			return &storage.AmbiguousIDError{IDs: matches}
		}
		if !found {
			return storage.ErrNotFound
		}
		return nil
	})
	return record, err
}

func (store *Store) Read(record storage.Record, destination io.Writer) (err error) {
	if err := validateRecord(record); err != nil {
		return err
	}
	var file *os.File
	err = store.locked(func() error {
		stored, err := store.record(record.Kind, record.ID)
		if errors.Is(err, os.ErrNotExist) {
			return storage.ErrNotFound
		}
		if err != nil {
			return err
		}
		if stored.Blob != record.Blob || stored.Revision != record.Revision ||
			!stored.Expires.IsZero() && !store.now().Before(stored.Expires) {
			return storage.ErrNotFound
		}
		file, err = store.openBlob(stored.Blob)
		if err != nil {
			return err
		}
		acquired, err := filelock.Shared(file)
		if err == nil && !acquired {
			err = fmt.Errorf("blob is exclusively leased")
		}
		if err != nil {
			failed := file
			file = nil
			return errors.Join(err, failed.Close())
		}
		return nil
	})
	if err != nil {
		if file != nil {
			return errors.Join(err, file.Close())
		}
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	actual, err := hashFile(file)
	if err != nil {
		return err
	}
	if actual != record.Blob {
		return fmt.Errorf("corrupt blob %s", record.Blob)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err = io.Copy(destination, file)
	return err
}

func (store *Store) Prune(now time.Time) error {
	return store.locked(func() error {
		kinds, err := store.entries("records")
		if err != nil {
			return err
		}
		retained := make(map[string]bool)
		for _, kind := range kinds {
			if !validKind(kind.Name()) {
				return fmt.Errorf("unexpected storage namespace %q", kind.Name())
			}
			records, err := store.entries(filepath.Join("records", kind.Name()))
			if err != nil {
				return err
			}
			for _, entry := range records {
				id := strings.TrimSuffix(entry.Name(), ".json")
				record, err := store.record(kind.Name(), id)
				if err != nil {
					return err
				}
				if !record.Expires.IsZero() && !now.Before(record.Expires) {
					if err := store.root.Remove(filepath.Join("records", record.Kind, record.ID+".json")); err != nil {
						return err
					}
				} else {
					retained[record.Blob] = true
				}
			}
		}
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
			for _, child := range children {
				if len(child.Name()) != 62 || !validHex(child.Name(), 62) {
					return fmt.Errorf("unexpected blob name %q", child.Name())
				}
				if err := store.pruneBlob(filepath.Join(name, child.Name()), retained[shard.Name()+child.Name()]); err != nil {
					return err
				}
			}
			children, err = store.entries(name)
			if err != nil {
				return err
			}
			if len(children) == 0 {
				if err := store.root.Remove(name); err != nil {
					return err
				}
			}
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
			}
		}
		return nil
	})
}

func (store *Store) pruneBlob(name string, retained bool) error {
	if retained {
		return nil
	}
	file, err := store.open(name, os.O_RDWR, false)
	if err != nil {
		return err
	}
	acquired, leaseErr := filelock.Try(file)
	if err := errors.Join(leaseErr, file.Close()); err != nil {
		return err
	}
	if !acquired {
		return nil
	}
	return store.root.Remove(name)
}
