package runnerpool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func uncheckedLedger(t *testing.T, records []diskRecord) []byte {
	t.Helper()
	if records == nil {
		records = []diskRecord{}
	}
	payload, err := json.Marshal(ledgerPayload{Version: ledgerVersion, Records: records})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	data, err := json.Marshal(diskLedger{Version: ledgerVersion, Records: records, Checksum: hex.EncodeToString(sum[:])})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func testDiskRecord(id string) diskRecord {
	req := testRequest()
	return diskRecord{
		ID: id, Runner: req.Runner, Concurrency: req.Concurrency, Pool: req.Pool,
		Capacity: req.Capacity, Reservation: req.Reservation, Exclusive: req.Exclusive,
		RunID: req.RunID, JobID: req.JobID, Attempt: req.Attempt,
	}
}

func TestMalformedLedgersFailClosed(t *testing.T) {
	first := testDiskRecord(strings.Repeat("a", 32))
	second := testDiskRecord(strings.Repeat("b", 32))
	validEmpty := uncheckedLedger(t, nil)
	var empty diskLedger
	if err := json.Unmarshal(validEmpty, &empty); err != nil {
		t.Fatal(err)
	}
	empty.Checksum = strings.Repeat("0", 64)
	badChecksum, err := json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	duplicate := second
	duplicate.ID = first.ID
	badCapacity := second
	badCapacity.Capacity.CPU++
	badConcurrency := second
	badConcurrency.Pool = "different-pool"
	badConcurrency.Concurrency++
	deviceA, deviceB := first, second
	deviceA.Exclusive, deviceB.Exclusive = []string{"gpu"}, []string{"gpu"}
	overflowA, overflowB := first, second
	overflowA.Capacity = Budget{CPU: math.MaxInt64, Memory: 2000}
	overflowB.Capacity = overflowA.Capacity
	overflowA.Reservation = Budget{CPU: math.MaxInt64 - 1, Memory: 1}
	overflowB.Reservation = Budget{CPU: 2, Memory: 1}
	invalidRecord := first
	invalidRecord.Reservation.CPU = 0

	cases := map[string][]byte{
		"empty":                 {},
		"truncated":             []byte(`{"version":1`),
		"null document":         []byte(`null`),
		"null records":          []byte(`{"version":1,"records":null,"checksum":""}`),
		"missing checksum":      []byte(`{"version":1,"records":[]}`),
		"wrong checksum":        badChecksum,
		"unknown field":         bytes.Replace(validEmpty, []byte(`"checksum"`), []byte(`"unknown":0,"checksum"`), 1),
		"duplicate field":       bytes.Replace(validEmpty, []byte(`"version":1`), []byte(`"version":1,"version":1`), 1),
		"trailing document":     append(append([]byte(nil), validEmpty...), []byte(`{}`)...),
		"duplicate lease ID":    uncheckedLedger(t, []diskRecord{first, duplicate}),
		"inconsistent capacity": uncheckedLedger(t, []diskRecord{first, badCapacity}),
		"inconsistent runner":   uncheckedLedger(t, []diskRecord{first, badConcurrency}),
		"duplicate device":      uncheckedLedger(t, []diskRecord{deviceA, deviceB}),
		"capacity overflow":     uncheckedLedger(t, []diskRecord{overflowA, overflowB}),
		"invalid reservation":   uncheckedLedger(t, []diskRecord{invalidRecord}),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			root := testRoot(t)
			a := testAllocator(t, root)
			mustList(t, a)
			path := filepath.Join(root, ledgerName)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if records, err := a.List(context.Background()); err == nil || records != nil {
				t.Fatalf("list accepted malformed state: records=%+v err=%v", records, err)
			}
			if lease, ok, err := a.TryAcquire(context.Background(), testRequest()); err == nil || ok || lease != nil {
				t.Fatalf("acquire accepted malformed state: lease=%v ok=%v err=%v", lease, ok, err)
			}
			if err := a.Recover(context.Background(), first.ID); err == nil {
				t.Fatal("recover accepted malformed state")
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(data, after) {
				t.Fatalf("malformed ledger was modified: %v", err)
			}
		})
	}
}

func TestValidLedgerWhitespaceAndOversize(t *testing.T) {
	root := testRoot(t)
	a := testAllocator(t, root)
	mustList(t, a)
	path := filepath.Join(root, ledgerName)
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, uncheckedLedger(t, nil), "", "  "); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pretty.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if records := mustList(t, a); len(records) != 0 {
		t.Fatalf("valid whitespace ledger: %+v", records)
	}
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	truncateErr := file.Truncate(maxLedgerBytes + 1)
	if err := errors.Join(truncateErr, file.Close()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.List(context.Background()); err == nil {
		t.Fatal("oversized ledger accepted")
	}
}

func TestMissingLedgerOrOwnerDoesNotFreeResources(t *testing.T) {
	t.Run("missing ledger", func(t *testing.T) {
		root := testRoot(t)
		a := testAllocator(t, root)
		lease := mustAcquire(t, a, testRequest())
		if err := os.Remove(filepath.Join(root, ledgerName)); err != nil {
			t.Fatal(err)
		}
		if _, err := a.List(context.Background()); err == nil {
			t.Fatal("missing ledger with owner files treated as empty")
		}
		if _, ok, err := a.TryAcquire(context.Background(), testRequest()); err == nil || ok {
			t.Fatalf("admitted after ledger disappeared: ok=%v err=%v", ok, err)
		}
		if err := a.Recover(context.Background(), lease.ID()); err == nil {
			t.Fatal("recovered through missing ledger")
		}
		if err := lease.Release(context.Background()); err == nil {
			t.Fatal("released through missing ledger")
		}
	})
	t.Run("missing owner", func(t *testing.T) {
		root := testRoot(t)
		a := testAllocator(t, root)
		lease := mustAcquire(t, a, testRequest())
		path := filepath.Join(root, ownerName(lease.ID()))
		saved := path + ".saved"
		if err := os.Rename(path, saved); err != nil {
			t.Fatal(err)
		}
		if _, err := a.List(context.Background()); err == nil {
			t.Fatal("missing owner accepted")
		}
		other := testRequest()
		other.Pool, other.Runner = "other", "other"
		if _, ok, err := a.TryAcquire(context.Background(), other); err == nil || ok {
			t.Fatalf("admitted with missing owner: ok=%v err=%v", ok, err)
		}
		if err := a.Recover(context.Background(), lease.ID()); err == nil {
			t.Fatal("recovered with missing owner lock")
		}
		if err := lease.Release(context.Background()); err == nil {
			t.Fatal("released with missing owner lock")
		}
		if err := os.Rename(saved, path); err != nil {
			t.Fatal(err)
		}
		if records := mustList(t, a); len(records) != 1 || !records[0].Active {
			t.Fatalf("failed operations released the owner: %+v", records)
		}
		mustRelease(t, lease)
	})
}

func TestReleaseRejectsChangedRecord(t *testing.T) {
	root := testRoot(t)
	a := testAllocator(t, root)
	lease := mustAcquire(t, a, testRequest())
	path := filepath.Join(root, ledgerName)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	modified := lease.handle.record
	modified.JobID = "changed"
	data, err := encodeLedger([]diskRecord{modified})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(context.Background()); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("released modified record: %v", err)
	}
	if records := mustList(t, a); len(records) != 1 || !records[0].Active {
		t.Fatalf("changed record was released: %+v", records)
	}
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	mustRelease(t, lease)
}
