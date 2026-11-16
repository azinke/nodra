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
	Version  int             `json:"version"`
	Kind     string          `json:"kind"`
	ID       string          `json:"id"`
	Blob     string          `json:"blob"`
	Revision string          `json:"revision,omitempty"`
	Created  time.Time       `json:"created"`
	Expires  time.Time       `json:"expires,omitempty"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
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
