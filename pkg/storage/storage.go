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
	Created  time.Time       `json:"created"`
	Expires  time.Time       `json:"expires,omitempty"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// Store publishes a blob and its retaining record as one transaction.
// Implementations verify content before replay and coordinate replay with pruning.
type Store interface {
	NewWriter() (Writer, error)
	// Update atomically replaces a retained blob if record.Blob still matches.
	// The record's original creation time and expiry are preserved.
	Update(record Record, source io.Reader) (Record, error)
	Lookup(kind, prefix string, now time.Time) (Record, error)
	Read(Record, io.Writer) error
	Prune(time.Time) error
}

type Writer interface {
	io.Writer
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
