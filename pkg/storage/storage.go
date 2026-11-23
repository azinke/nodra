// Package storage defines content-addressed blobs and the records that retain them.
package storage

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
)

var (
	ErrNotFound  = errors.New("record not found or expired")
	ErrAmbiguous = errors.New("ambiguous ID prefix; use more characters")
	ErrInvalidID = errors.New("expected a lowercase hexadecimal ID prefix of 2 to 64 characters")
	ErrConflict  = errors.New("storage record changed")
	ErrExpired   = errors.New("storage publication expired before commit")
)

// AmbiguousIDError lists all unexpired full IDs matching a prefix.
type AmbiguousIDError struct {
	IDs []string
}

func (err *AmbiguousIDError) Error() string {
	return ErrAmbiguous.Error() + ": " + strings.Join(err.IDs, ", ")
}

func (err *AmbiguousIDError) Unwrap() error { return ErrAmbiguous }

type Record struct {
	Version  int       `json:"version"`
	Kind     string    `json:"kind"`
	ID       string    `json:"id"`
	Blob     string    `json:"blob"`
	Revision string    `json:"revision,omitempty"`
	Created  time.Time `json:"created"`
	Expires  time.Time `json:"expires,omitempty"`
	// Retain protects an unexpired record from age-based pruning. Expired
	// retained records remain eligible for expiration cleanup.
	Retain   bool            `json:"retain,omitempty"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// KindStats summarizes records and retained blob bytes for one logical kind.
// Blob bytes may be shared with other kinds and therefore do not add up to the
// store-wide unique blob byte count.
type KindStats struct {
	Records            int       `json:"records"`
	ExpiredRecords     int       `json:"expired_records"`
	MissingBlobRecords int       `json:"missing_blob_records"`
	OldestCreated      time.Time `json:"oldest_created,omitzero"`
	NewestCreated      time.Time `json:"newest_created,omitzero"`
	NextExpiry         time.Time `json:"next_expiry,omitzero"`
	LogicalBlobBytes   int64     `json:"logical_blob_bytes"`
	UniqueBlobBytes    int64     `json:"unique_blob_bytes"`
	RecordBytes        int64     `json:"record_bytes"`
}

// Stats is a consistent snapshot of the local store. TotalBytes includes
// currently present blobs, record files, and staged temporary files.
type Stats struct {
	GeneratedAt        time.Time            `json:"generated_at"`
	Kinds              map[string]KindStats `json:"kinds"`
	UniqueBlobBytes    int64                `json:"unique_blob_bytes"`
	OrphanBlobs        int                  `json:"orphan_blobs"`
	OrphanBlobBytes    int64                `json:"orphan_blob_bytes"`
	MissingBlobRecords int                  `json:"missing_blob_records"`
	RecordBytes        int64                `json:"record_bytes"`
	TemporaryFiles     int                  `json:"temporary_files"`
	TemporaryBytes     int64                `json:"temporary_bytes"`
	TotalBytes         int64                `json:"total_bytes"`
}

// PruneOptions selects expired records and unexpired records older than Before.
// Retired lists additional record IDs by physical kind that a caller has already
// determined are obsolete. Kinds limits all selections to the given logical
// kinds. An empty Kinds slice also collects orphan blobs and temporary files.
type PruneOptions struct {
	Before  time.Time
	Kinds   []string
	Retired map[string][]string
	DryRun  bool
}

// PruneResult reports selected records and content actually reclaimed.
// EstimatedReclaimableBytes, TemporaryFiles, and TemporaryBytes are populated
// for dry runs; an estimate may exceed actual reclamation when a blob is leased
// by a reader and cannot be removed.
type PruneResult struct {
	DryRun                    bool           `json:"dry_run"`
	ExpiredRecords            int            `json:"expired_records"`
	OlderRecords              int            `json:"older_records"`
	RetiredRecords            int            `json:"retired_records,omitempty"`
	RecordsByKind             map[string]int `json:"records_by_kind"`
	EstimatedReclaimableBytes int64          `json:"estimated_reclaimable_bytes"`
	TemporaryFiles            int            `json:"temporary_files"`
	TemporaryBytes            int64          `json:"temporary_bytes"`
	ReclaimedBlobBytes        int64          `json:"reclaimed_blob_bytes"`
	ReclaimedBlobs            int            `json:"reclaimed_blobs"`
	RemovedTemporaryFiles     int            `json:"removed_temporary_files"`
}

// RecordDeleter removes an exact record identity and collects unreferenced
// content. Implementations should coordinate deletion with readers.
type RecordDeleter interface {
	DeleteRecord(kind, id string) (bool, error)
}

// RecordExpirer moves a record's expiry no later than the given time. It never
// extends an expiry, so it is safe while runs are active.
type RecordExpirer interface {
	ExpireRecord(kind, id string, at time.Time) error
}

// Store publishes a blob and its retaining record as one transaction.
// Implementations verify content before replay and coordinate replay with pruning.
// Publications reject elapsed nonzero expiry immediately before committing.
// Every publication assigns a new opaque revision; old records may lack one.
// Publication errors may follow an atomic commit (for example, directory sync
// failure). Callers must inspect the retained record before retrying.
type Store interface {
	NewWriter() (Writer, error)
	// Update atomically replaces a retained blob if Blob and Revision still match.
	// The record's original creation time and expiry are preserved.
	Update(record Record, source io.Reader) (Record, error)
	// Lookup resolves a unique ID prefix among records unexpired at now. A zero
	// now disables the expiry filter so expired records can be replaced.
	Lookup(kind, prefix string, now time.Time) (Record, error)
	// Read returns ErrNotFound when the record is missing, expired, or no
	// longer matches the requested Blob and Revision. A missing blob is a storage error.
	Read(Record, io.Writer) error
	Prune(time.Time) error
}

// ExpiringStore supports conditional replacement of expired records using the
// same clock as publication and replay.
type ExpiringStore interface {
	Store
	Now() time.Time
	// ReplaceExpired replaces only the matching Blob and Revision after expiry.
	// It resets creation time and expiry, preserving identity and metadata.
	// A changed, missing, or no longer expired record returns ErrConflict.
	ReplaceExpired(record Record, expiry time.Time, source io.Reader) (Record, error)
}

type Writer interface {
	io.Writer
	// Commit publishes a new record only if its kind and ID do not exist.
	Commit(Record) (Record, error)
	// Close discards an uncommitted write; committed content is retained.
	io.Closer
}

func Publish(store Store, record Record, source io.Reader) (result Record, err error) {
	writer, err := store.NewWriter()
	if err != nil {
		return Record{}, err
	}
	defer func() { err = errors.Join(err, writer.Close()) }()
	if _, err := io.Copy(writer, source); err != nil {
		return Record{}, err
	}
	return writer.Commit(record)
}
