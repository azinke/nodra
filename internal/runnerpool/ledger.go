package runnerpool

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/azinke/nodra/internal/filelock"
)

const (
	ledgerName       = "ledger.json"
	ledgerVersion    = 1
	maxLedgerBytes   = 64 << 20
	maxIdentityBytes = 4096
	maxDevices       = 4096
	ownerPrefix      = ".owner-"
	ownerSuffix      = ".lock"
)

type diskRecord struct {
	ID          string   `json:"id"`
	Runner      string   `json:"runner"`
	Concurrency int      `json:"concurrency"`
	Pool        string   `json:"pool"`
	Capacity    Budget   `json:"capacity"`
	Reservation Budget   `json:"reservation"`
	Exclusive   []string `json:"exclusive,omitempty"`
	RunID       string   `json:"run_id"`
	JobID       string   `json:"job_id"`
	Attempt     int      `json:"attempt"`
}

type ledgerPayload struct {
	Version int          `json:"version"`
	Records []diskRecord `json:"records"`
}

type diskLedger struct {
	Version  int          `json:"version"`
	Records  []diskRecord `json:"records"`
	Checksum string       `json:"checksum"`
}

type ledgerSnapshot struct {
	records []diskRecord
	info    os.FileInfo
	hash    [sha256.Size]byte
}

type poolTotal struct {
	capacity Budget
	used     Budget
}

type runnerTotal struct {
	concurrency int
	count       int
}

type ledgerTotals struct {
	pools   map[string]poolTotal
	runners map[string]runnerTotal
	devices map[string]struct{}
}

func validateRequest(req Request) error {
	for _, field := range []struct {
		name  string
		value string
	}{
		{"runner", req.Runner}, {"pool", req.Pool}, {"run ID", req.RunID}, {"job ID", req.JobID},
	} {
		if !validIdentity(field.value) {
			return fmt.Errorf("invalid %s", field.name)
		}
	}
	if req.Concurrency <= 0 {
		return errors.New("runner concurrency must be positive")
	}
	if req.Attempt <= 0 {
		return errors.New("attempt must be positive")
	}
	if req.Capacity.CPU <= 0 || req.Capacity.Memory <= 0 {
		return errors.New("pool CPU and memory capacity must be positive")
	}
	if req.Reservation.CPU <= 0 || req.Reservation.Memory <= 0 {
		return errors.New("CPU and memory reservation must be positive")
	}
	if req.Reservation.CPU > req.Capacity.CPU || req.Reservation.Memory > req.Capacity.Memory {
		return errors.New("reservation exceeds pool capacity")
	}
	if len(req.Exclusive) > maxDevices {
		return fmt.Errorf("too many exclusive devices (maximum %d)", maxDevices)
	}
	seen := make(map[string]struct{}, len(req.Exclusive))
	for _, device := range req.Exclusive {
		if !validIdentity(device) {
			return errors.New("invalid exclusive device identity")
		}
		if _, exists := seen[device]; exists {
			return fmt.Errorf("duplicate exclusive device %q", device)
		}
		seen[device] = struct{}{}
	}
	return nil
}

func validIdentity(value string) bool {
	if value == "" || len(value) > maxIdentityBytes || !utf8.ValidString(value) || strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func randomID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate lease identity: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

func ownerName(id string) string { return ownerPrefix + id + ownerSuffix }

func createOwner(dir *stateDir) (string, *os.File, error) {
	for i := 0; i < 16; i++ {
		id, err := randomID()
		if err != nil {
			return "", nil, err
		}
		file, err := dir.createFile(ownerName(id))
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", nil, fmt.Errorf("create lease owner: %w", err)
		}
		locked, err := filelock.Try(file)
		if err != nil {
			return "", file, fmt.Errorf("lock new lease owner: %w", err)
		}
		if !locked {
			return "", file, errors.New("new lease owner is unexpectedly locked")
		}
		if err := file.Sync(); err != nil {
			return "", file, fmt.Errorf("sync lease owner: %w", err)
		}
		if err := dir.sync(); err != nil {
			return "", file, err
		}
		return id, file, nil
	}
	return "", nil, errors.New("could not create a unique lease owner")
}

func ownerActive(dir *stateDir, id string) (active bool, err error) {
	file, err := dir.openExisting(ownerName(id), true)
	if err != nil {
		return false, fmt.Errorf("open lease owner %s: %w", id, err)
	}
	defer func() { err = errors.Join(err, closeFile(file, "lease owner probe")) }()
	locked, err := filelock.Try(file)
	if err != nil {
		return false, fmt.Errorf("check lease owner %s: %w", id, err)
	}
	return !locked, nil
}

func (record diskRecord) request() Request {
	return Request{
		Runner: record.Runner, Concurrency: record.Concurrency, Pool: record.Pool,
		Capacity: record.Capacity, Reservation: record.Reservation, Exclusive: record.Exclusive,
		RunID: record.RunID, JobID: record.JobID, Attempt: record.Attempt,
	}
}

func (record diskRecord) public(active bool) Record {
	return Record{
		ID: record.ID, Runner: record.Runner, Concurrency: record.Concurrency, Pool: record.Pool,
		Capacity: record.Capacity, Reservation: record.Reservation,
		Exclusive: append([]string(nil), record.Exclusive...),
		RunID:     record.RunID, JobID: record.JobID, Attempt: record.Attempt, Active: active,
	}
}

func sameRecord(a, b diskRecord) bool {
	return a.ID == b.ID && a.Runner == b.Runner && a.Concurrency == b.Concurrency &&
		a.Pool == b.Pool && a.Capacity == b.Capacity && a.Reservation == b.Reservation &&
		slices.Equal(a.Exclusive, b.Exclusive) && a.RunID == b.RunID &&
		a.JobID == b.JobID && a.Attempt == b.Attempt
}

func findRecord(records []diskRecord, id string) int {
	for i := range records {
		if records[i].ID == id {
			return i
		}
	}
	return -1
}

func removeRecord(records []diskRecord, index int) []diskRecord {
	result := make([]diskRecord, 0, len(records)-1)
	result = append(result, records[:index]...)
	return append(result, records[index+1:]...)
}

func summarize(records []diskRecord) (ledgerTotals, error) {
	totals := ledgerTotals{
		pools: make(map[string]poolTotal), runners: make(map[string]runnerTotal),
		devices: make(map[string]struct{}),
	}
	ids := make(map[string]struct{}, len(records))
	for i, record := range records {
		if !validID(record.ID) {
			return totals, fmt.Errorf("record %d has an invalid lease ID", i)
		}
		if _, exists := ids[record.ID]; exists {
			return totals, fmt.Errorf("duplicate lease ID %s", record.ID)
		}
		ids[record.ID] = struct{}{}
		if err := validateRequest(record.request()); err != nil {
			return totals, fmt.Errorf("record %s: %w", record.ID, err)
		}

		pool, exists := totals.pools[record.Pool]
		if exists && pool.capacity != record.Capacity {
			return totals, fmt.Errorf("inconsistent capacity for pool %q", record.Pool)
		}
		pool.capacity = record.Capacity
		if pool.used.CPU > pool.capacity.CPU-record.Reservation.CPU ||
			pool.used.Memory > pool.capacity.Memory-record.Reservation.Memory {
			return totals, fmt.Errorf("reservations exceed capacity for pool %q", record.Pool)
		}
		pool.used.CPU += record.Reservation.CPU
		pool.used.Memory += record.Reservation.Memory
		totals.pools[record.Pool] = pool

		runner, exists := totals.runners[record.Runner]
		if exists && runner.concurrency != record.Concurrency {
			return totals, fmt.Errorf("inconsistent concurrency for runner %q", record.Runner)
		}
		runner.concurrency = record.Concurrency
		if runner.count >= runner.concurrency {
			return totals, fmt.Errorf("reservations exceed concurrency for runner %q", record.Runner)
		}
		runner.count++
		totals.runners[record.Runner] = runner
		for _, device := range record.Exclusive {
			if _, exists := totals.devices[device]; exists {
				return totals, fmt.Errorf("exclusive device %q is reserved more than once", device)
			}
			totals.devices[device] = struct{}{}
		}
	}
	return totals, nil
}

func (totals ledgerTotals) available(req Request) (bool, error) {
	pool, poolExists := totals.pools[req.Pool]
	runner, runnerExists := totals.runners[req.Runner]
	if poolExists && pool.capacity != req.Capacity {
		return false, fmt.Errorf("capacity for pool %q differs from existing reservations", req.Pool)
	}
	if runnerExists && runner.concurrency != req.Concurrency {
		return false, fmt.Errorf("concurrency for runner %q differs from existing reservations", req.Runner)
	}
	if pool.used.CPU > req.Capacity.CPU-req.Reservation.CPU ||
		pool.used.Memory > req.Capacity.Memory-req.Reservation.Memory ||
		runner.count >= req.Concurrency {
		return false, nil
	}
	for _, device := range req.Exclusive {
		if _, exists := totals.devices[device]; exists {
			return false, nil
		}
	}
	return true, nil
}

func encodeLedger(records []diskRecord) ([]byte, error) {
	if records == nil {
		records = []diskRecord{}
	}
	if _, err := summarize(records); err != nil {
		return nil, fmt.Errorf("invalid lease ledger: %w", err)
	}
	payload, err := json.Marshal(ledgerPayload{Version: ledgerVersion, Records: records})
	if err != nil {
		return nil, fmt.Errorf("encode lease ledger: %w", err)
	}
	checksum := sha256.Sum256(payload)
	data, err := json.Marshal(diskLedger{
		Version: ledgerVersion, Records: records, Checksum: hex.EncodeToString(checksum[:]),
	})
	if err != nil {
		return nil, fmt.Errorf("encode lease ledger: %w", err)
	}
	if len(data) > maxLedgerBytes {
		return nil, fmt.Errorf("lease ledger exceeds %d bytes", maxLedgerBytes)
	}
	return data, nil
}

func decodeLedger(data []byte) ([]diskRecord, ledgerTotals, error) {
	var ledger diskLedger
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&ledger); err != nil {
		return nil, ledgerTotals{}, fmt.Errorf("decode lease ledger: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, ledgerTotals{}, errors.New("lease ledger must contain exactly one JSON document")
	}
	if ledger.Version != ledgerVersion || ledger.Records == nil {
		return nil, ledgerTotals{}, errors.New("invalid lease ledger version or records")
	}
	canonical, err := json.Marshal(ledger)
	if err != nil {
		return nil, ledgerTotals{}, fmt.Errorf("encode lease ledger: %w", err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, data); err != nil || !bytes.Equal(compact.Bytes(), canonical) {
		return nil, ledgerTotals{}, errors.New("lease ledger has a noncanonical or duplicate field")
	}
	payload, err := json.Marshal(ledgerPayload{Version: ledger.Version, Records: ledger.Records})
	if err != nil {
		return nil, ledgerTotals{}, fmt.Errorf("encode lease ledger: %w", err)
	}
	checksum := sha256.Sum256(payload)
	if ledger.Checksum != hex.EncodeToString(checksum[:]) {
		return nil, ledgerTotals{}, errors.New("lease ledger checksum mismatch")
	}
	totals, err := summarize(ledger.Records)
	if err != nil {
		return nil, ledgerTotals{}, fmt.Errorf("invalid lease ledger: %w", err)
	}
	return ledger.Records, totals, nil
}

func readLedger(ctx context.Context, dir *stateDir) (ledgerSnapshot, ledgerTotals, error) {
	file, err := dir.openExisting(ledgerName, false)
	if errors.Is(err, os.ErrNotExist) {
		hasOwners, scanErr := dir.hasOwnerFiles(ctx)
		if scanErr != nil {
			return ledgerSnapshot{}, ledgerTotals{}, scanErr
		}
		if hasOwners {
			return ledgerSnapshot{}, ledgerTotals{}, errors.New("lease ledger is missing but owner files exist")
		}
		totals, err := summarize(nil)
		return ledgerSnapshot{records: []diskRecord{}}, totals, err
	}
	if err != nil {
		return ledgerSnapshot{}, ledgerTotals{}, fmt.Errorf("open lease ledger: %w", err)
	}
	data, info, readErr := readStateFile(ctx, file)
	if err := errors.Join(readErr, closeFile(file, "lease ledger")); err != nil {
		return ledgerSnapshot{}, ledgerTotals{}, err
	}
	records, totals, err := decodeLedger(data)
	if err != nil {
		return ledgerSnapshot{}, ledgerTotals{}, err
	}
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return ledgerSnapshot{}, ledgerTotals{}, err
		}
		owner, err := dir.openExisting(ownerName(record.ID), true)
		if err != nil {
			return ledgerSnapshot{}, ledgerTotals{}, fmt.Errorf("invalid owner for lease %s: %w", record.ID, err)
		}
		if err := closeFile(owner, "lease owner check"); err != nil {
			return ledgerSnapshot{}, ledgerTotals{}, err
		}
	}
	return ledgerSnapshot{records: records, info: info, hash: sha256.Sum256(data)}, totals, nil
}

type cancelReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func readStateFile(ctx context.Context, file *os.File) ([]byte, os.FileInfo, error) {
	before, err := file.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat lease ledger: %w", err)
	}
	if before.Size() > maxLedgerBytes || before.Size() < 0 {
		return nil, nil, fmt.Errorf("lease ledger exceeds %d bytes", maxLedgerBytes)
	}
	data, err := io.ReadAll(io.LimitReader(cancelReader{ctx, file}, maxLedgerBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read lease ledger: %w", err)
	}
	after, err := file.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat lease ledger: %w", err)
	}
	if len(data) > maxLedgerBytes || int64(len(data)) != before.Size() ||
		!os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return nil, nil, errors.New("lease ledger changed while being read")
	}
	return data, after, nil
}

func verifyLedger(ctx context.Context, dir *stateDir, expected ledgerSnapshot) error {
	file, err := dir.openExisting(ledgerName, false)
	if errors.Is(err, os.ErrNotExist) && expected.info == nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lease ledger disappeared or is unsafe: %w", err)
	}
	if expected.info == nil {
		return errors.Join(errors.New("unexpected lease ledger appeared"), closeFile(file, "lease ledger"))
	}
	data, info, readErr := readStateFile(ctx, file)
	if err := errors.Join(readErr, closeFile(file, "lease ledger")); err != nil {
		return err
	}
	if !os.SameFile(info, expected.info) || sha256.Sum256(data) != expected.hash {
		return errors.New("lease ledger changed during transaction")
	}
	return nil
}

var syncLedgerDirectory = func(dir *stateDir) error { return dir.sync() }

func writeLedger(ctx context.Context, dir *stateDir, expected ledgerSnapshot, records []diskRecord) (committed bool, next ledgerSnapshot, err error) {
	if err := ctx.Err(); err != nil {
		return false, next, err
	}
	data, err := encodeLedger(records)
	if err != nil {
		return false, next, err
	}
	var (
		file *os.File
		name string
	)
	for i := 0; i < 16; i++ {
		id, randomErr := randomID()
		if randomErr != nil {
			return false, next, randomErr
		}
		name = ".ledger-" + id + ".tmp"
		file, err = dir.createFile(name)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return false, next, fmt.Errorf("create lease ledger staging file: %w", err)
		}
		break
	}
	if file == nil {
		return false, next, errors.New("could not create a unique ledger staging file")
	}
	info, statErr := file.Stat()
	if statErr != nil {
		return false, next, errors.Join(fmt.Errorf("stat ledger staging file: %w", statErr), closeFile(file, "ledger staging file"))
	}
	createdInfo := info
	defer func() {
		if file != nil {
			err = errors.Join(err, closeFile(file, "ledger staging file"))
		}
		if !committed {
			cleanupErr := dir.removeOwned(name, createdInfo)
			if cleanupErr == nil {
				cleanupErr = dir.sync()
			}
			err = errors.Join(err, cleanupErr)
		}
	}()
	written, err := file.Write(data)
	if err != nil {
		return false, next, fmt.Errorf("write lease ledger: %w", err)
	}
	if written != len(data) {
		return false, next, fmt.Errorf("write lease ledger: %w", io.ErrShortWrite)
	}
	if err := file.Sync(); err != nil {
		return false, next, fmt.Errorf("sync lease ledger: %w", err)
	}
	info, err = file.Stat()
	if err != nil {
		return false, next, fmt.Errorf("stat ledger staging file: %w", err)
	}
	if err := closeFile(file, "ledger staging file"); err != nil {
		file = nil
		return false, next, err
	}
	file = nil
	if err := ctx.Err(); err != nil {
		return false, next, err
	}
	if err := verifyLedger(ctx, dir, expected); err != nil {
		return false, next, err
	}
	if err := ctx.Err(); err != nil {
		return false, next, err
	}
	if err := dir.rename(name, ledgerName, createdInfo); err != nil {
		return false, next, fmt.Errorf("replace lease ledger: %w", err)
	}
	committed = true
	next = ledgerSnapshot{records: records, info: info, hash: sha256.Sum256(data)}
	if err := syncLedgerDirectory(dir); err != nil {
		return true, next, err
	}
	return true, next, nil
}
