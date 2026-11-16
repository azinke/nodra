package local

import (
	"encoding/json"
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

func TestLookupRejectsSymlinkedKind(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require additional privileges on Windows")
	}
	store := testStore(t)
	record, err := storage.Publish(store, testRecord("symlink", time.Time{}), strings.NewReader("content"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(store.path, "records", record.Kind), filepath.Join(store.path, "relocated")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../relocated", filepath.Join(store.path, "records", record.Kind)); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{record.ID[:2], record.ID} {
		if _, err := store.Lookup(record.Kind, prefix, store.Now()); err == nil || errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("symlinked kind lookup = %v", err)
		}
	}
}

func TestSameContentConditionalRecords(t *testing.T) {
	for _, kind := range []string{"logs", "runs", "artifacts", "cache"} {
		t.Run(kind, func(t *testing.T) {
			store := testStore(t)
			now := time.Now()
			store.now = func() time.Time { return now }
			record := testRecord("same-content", now.Add(time.Hour))
			record.Kind = kind
			if kind == "runs" {
				record.ID = record.ID[:32]
			}
			initial, err := storage.Publish(store, record, strings.NewReader("same"))
			if err != nil {
				t.Fatal(err)
			}
			updated, err := store.Update(initial, strings.NewReader("same"))
			if err != nil {
				t.Fatal(err)
			}
			if initial.Revision == "" || updated.Revision == initial.Revision || updated.Blob != initial.Blob {
				t.Fatalf("same-content update did not change only generation: %+v, %+v", initial, updated)
			}
			assertStale := func(stale storage.Record) {
				t.Helper()
				if _, err := store.Update(stale, strings.NewReader("stale")); !errors.Is(err, storage.ErrConflict) {
					t.Fatalf("stale update = %v", err)
				}
				if err := store.Read(stale, io.Discard); !errors.Is(err, storage.ErrNotFound) {
					t.Fatalf("stale read = %v", err)
				}
			}
			assertStale(initial)
			now = record.Expires
			if err := store.Prune(now); err != nil {
				t.Fatal(err)
			}
			record = updated
			record.Created, record.Expires = now, now.Add(time.Hour)
			recreated, err := storage.Publish(store, record, strings.NewReader("same"))
			if err != nil {
				t.Fatal(err)
			}
			if recreated.Revision == updated.Revision || recreated.Blob != updated.Blob {
				t.Fatalf("recreation reused generation or changed content: %+v, %+v", updated, recreated)
			}
			assertStale(updated)
			if _, err := store.ReplaceExpired(updated, now.Add(2*time.Hour), strings.NewReader("stale")); !errors.Is(err, storage.ErrConflict) {
				t.Fatalf("stale expired replacement = %v", err)
			}
			if err := store.Read(recreated, io.Discard); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLegacyRecordWithoutRevision(t *testing.T) {
	store := testStore(t)
	record, err := storage.Publish(store, testRecord("legacy", time.Time{}), strings.NewReader("same"))
	if err != nil {
		t.Fatal(err)
	}
	record.Revision = ""
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.path, "records", record.Kind, record.ID+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	legacy, err := store.Lookup(record.Kind, record.ID, store.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Read(legacy, io.Discard); err != nil {
		t.Fatal(err)
	}
	updated, err := store.Update(legacy, strings.NewReader("same"))
	if err != nil {
		t.Fatal(err)
	}
	if updated.Revision == "" || updated.Blob != legacy.Blob {
		t.Fatalf("legacy upgrade = %+v", updated)
	}
	if _, err := store.Update(legacy, strings.NewReader("stale")); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("legacy stale update = %v", err)
	}
	if err := store.Read(legacy, io.Discard); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("legacy stale read = %v", err)
	}
}

func TestGenericExpiryCheckedAtFinalPublication(t *testing.T) {
	for _, mode := range []string{"create", "update", "replace"} {
		t.Run(mode, func(t *testing.T) {
			store := testStore(t)
			now := time.Now()
			store.now = func() time.Time { return now }
			record := testRecord("final-expiry", now.Add(time.Hour))
			var err error
			if mode != "create" {
				record, err = storage.Publish(store, record, strings.NewReader("old"))
				if err != nil {
					t.Fatal(err)
				}
			}
			expiry := record.Expires
			if mode == "replace" {
				now = record.Expires
				expiry = now.Add(time.Hour)
			}
			advanced, checks := false, 0
			store.now = func() time.Time {
				if advanced {
					checks++
					if mode == "create" || checks > 1 {
						return expiry
					}
				}
				return now
			}
			source := advanceReader{reader: strings.NewReader("late"), advance: func() { advanced = true }}
			switch mode {
			case "create":
				_, err = storage.Publish(store, record, source)
			case "update":
				_, err = store.Update(record, source)
			case "replace":
				_, err = store.ReplaceExpired(record, expiry, source)
			}
			if !errors.Is(err, storage.ErrExpired) {
				t.Fatalf("late publication = %v", err)
			}
			retained, err := store.Lookup(record.Kind, record.ID, time.Time{})
			if mode == "create" {
				if !errors.Is(err, storage.ErrNotFound) {
					t.Fatalf("late creation visible: %+v, %v", retained, err)
				}
			} else if err != nil || retained.Blob != record.Blob || retained.Revision != record.Revision || !retained.Expires.Equal(record.Expires) {
				t.Fatalf("late replacement changed record: %+v, %v", retained, err)
			}
			if err := store.Prune(expiry); err != nil {
				t.Fatal(err)
			}
			blobs, err := store.entries("blobs")
			if err != nil || len(blobs) != 0 {
				t.Fatalf("failed publication left retained blobs: %v, %v", blobs, err)
			}
		})
	}
}

func TestGenericExpiredReplacementPreservesMetadata(t *testing.T) {
	store := testStore(t)
	now := time.Now()
	store.now = func() time.Time { return now }
	record := testRecord("expired", now.Add(time.Hour))
	record.Metadata = json.RawMessage(`{"retained":true}`)
	old, err := storage.Publish(store, record, strings.NewReader("same"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReplaceExpired(old, now.Add(2*time.Hour), strings.NewReader("same")); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("replaced live record: %v", err)
	}
	now = old.Expires
	stale := old
	old.Metadata = json.RawMessage(`{"retained":false}`)
	replacement, err := store.ReplaceExpired(old, now.Add(time.Hour), strings.NewReader("same"))
	if err != nil {
		t.Fatal(err)
	}
	if replacement.Blob != stale.Blob || replacement.Revision == stale.Revision ||
		string(replacement.Metadata) != string(stale.Metadata) ||
		!replacement.Created.Equal(now) || !replacement.Expires.Equal(now.Add(time.Hour)) {
		t.Fatalf("replacement changed identity or metadata: %+v", replacement)
	}
	if _, err := store.ReplaceExpired(stale, now.Add(2*time.Hour), strings.NewReader("stale")); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("stale same-content replacement = %v", err)
	}
}
