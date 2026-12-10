package runnerpool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/azinke/nodra/internal/filelock"
)

// Budget expresses CPU in milli-CPUs and memory in bytes.
type Budget struct {
	CPU    int64 `json:"cpu"`
	Memory int64 `json:"memory"`
}

// Request describes one admission. Both dimensions of Capacity and Reservation
// must be positive, Reservation must fit in Capacity, and Attempt starts at 1.
type Request struct {
	Runner      string
	Concurrency int
	Pool        string
	Capacity    Budget
	Reservation Budget
	Exclusive   []string
	RunID       string
	JobID       string
	Attempt     int
}

// Record describes a persisted reservation. Active is determined from its
// owner's lock and can change immediately after List returns.
type Record struct {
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
	Active      bool     `json:"active"`
}

// Allocator coordinates leases through one private state root.
type Allocator struct {
	root string
}

type leaseState uint8

const (
	leaseActive leaseState = iota
	leaseReleased
	leaseQuarantined
)

// Lease holds an independent owner lock until Release or Quarantine.
type Lease struct {
	handle *leaseHandle
}

type leaseHandle struct {
	allocator *Allocator
	id        string
	record    diskRecord
	rootInfo  os.FileInfo
	owner     *os.File
	gate      chan struct{}
	state     leaseState
	finalErr  error
}

// New constructs an allocator without accessing the filesystem.
func New(root string) (*Allocator, error) {
	if !filepath.IsAbs(root) {
		return nil, errors.New("runner pool root must be an absolute path")
	}
	root = filepath.Clean(root)
	if filepath.Dir(root) == root {
		return nil, errors.New("runner pool root must not be a filesystem root")
	}
	return &Allocator{root: root}, nil
}

// TryAcquire returns false without an error when the transaction lock is busy
// or resources are exhausted. An error after publication may leave an inactive
// reservation; its ID is reported so it can be inspected and recovered.
func (a *Allocator) TryAcquire(ctx context.Context, req Request) (*Lease, bool, error) {
	if err := validateRequest(req); err != nil {
		return nil, false, err
	}
	req.Exclusive = append([]string(nil), req.Exclusive...)

	var (
		owner     *os.File
		record    diskRecord
		rootInfo  os.FileInfo
		admitted  bool
		published bool
	)
	err := a.transactionMode(ctx, true, true, func(dir *stateDir, syncTransaction func() error) error {
		snapshot, totals, err := readLedger(ctx, dir)
		if err != nil {
			return err
		}
		available, err := totals.available(req)
		if err != nil || !available {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := syncTransaction(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		// Once any owner file exists, a missing ledger is an error. Publish an
		// empty ledger first so interruption while creating an owner is safe.
		if snapshot.info == nil {
			_, next, err := writeLedger(ctx, dir, snapshot, snapshot.records)
			if err != nil {
				return err
			}
			snapshot = next
		}
		id, newOwner, err := createOwner(dir)
		owner = newOwner
		if err != nil {
			return err
		}
		record = diskRecord{
			ID: id, Runner: req.Runner, Concurrency: req.Concurrency, Pool: req.Pool,
			Capacity: req.Capacity, Reservation: req.Reservation,
			Exclusive: req.Exclusive, RunID: req.RunID, JobID: req.JobID, Attempt: req.Attempt,
		}
		rootInfo, err = dir.stat()
		if err != nil {
			return err
		}
		records := append(snapshot.records, record)
		published, _, err = writeLedger(ctx, dir, snapshot, records)
		if err != nil {
			return err
		}
		admitted = true
		return nil
	})
	if err != nil {
		if owner != nil {
			err = errors.Join(err, closeFile(owner, "lease owner"))
		}
		if published {
			err = fmt.Errorf("runner allocation %s may be retained after failed admission; inspect leases before recovery: %w", record.ID, err)
		}
		return nil, false, err
	}
	if !admitted {
		return nil, false, nil
	}
	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	return &Lease{handle: &leaseHandle{
		allocator: a, id: record.ID, record: record, rootInfo: rootInfo, owner: owner, gate: gate,
	}}, true, nil
}

// List returns all reservations, including orphans. Active reflects whether
// the associated owner lock was held when that particular record was checked.
func (a *Allocator) List(ctx context.Context) ([]Record, error) {
	var records []Record
	err := a.transaction(ctx, false, func(dir *stateDir) error {
		snapshot, _, err := readLedger(ctx, dir)
		if err != nil {
			return err
		}
		records = make([]Record, 0, len(snapshot.records))
		for _, record := range snapshot.records {
			if err := ctx.Err(); err != nil {
				return err
			}
			active, err := ownerActive(dir, record.ID)
			if err != nil {
				return err
			}
			records = append(records, record.public(active))
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}

// Recover removes an orphan reservation. Before calling it, the caller must
// independently verify that every external job using the resources has stopped.
// Recover refuses a lease whose owner lock is still held.
func (a *Allocator) Recover(ctx context.Context, id string) error {
	if !validID(id) {
		return errors.New("invalid lease ID")
	}
	return a.transaction(ctx, false, func(dir *stateDir) (err error) {
		snapshot, _, err := readLedger(ctx, dir)
		if err != nil {
			return err
		}
		index := findRecord(snapshot.records, id)
		if index < 0 {
			return fmt.Errorf("lease %s: %w", id, os.ErrNotExist)
		}
		owner, err := dir.openExisting(ownerName(id), true)
		if err != nil {
			return fmt.Errorf("open lease owner %s: %w", id, err)
		}
		defer func() { err = errors.Join(err, closeFile(owner, "lease owner probe")) }()
		acquired, err := filelock.Try(owner)
		if err != nil {
			return fmt.Errorf("check lease owner %s: %w", id, err)
		}
		if !acquired {
			return fmt.Errorf("lease %s is active and cannot be recovered", id)
		}
		records := removeRecord(snapshot.records, index)
		_, _, err = writeLedger(ctx, dir, snapshot, records)
		return err
	})
}

// Release removes the reservation after the caller has confirmed cleanup.
// If the transaction has not committed, an error leaves the owner lock held so
// Release can be retried. After Quarantine, Release is not permitted.
func (l *Lease) Release(ctx context.Context) error {
	if l == nil || l.handle == nil {
		return errors.New("invalid lease")
	}
	if ctx == nil {
		return errors.New("nil context")
	}
	wait, cancel := context.WithTimeout(ctx, transactionWait)
	defer cancel()
	handle := l.handle
	select {
	case <-wait.Done():
		return wait.Err()
	case <-handle.gate:
	}
	defer func() { handle.gate <- struct{}{} }()
	if err := wait.Err(); err != nil {
		return err
	}
	switch handle.state {
	case leaseReleased:
		return handle.finalErr
	case leaseQuarantined:
		return errors.Join(errors.New("quarantined lease must be explicitly recovered"), handle.finalErr)
	}
	committed := false
	err := handle.allocator.transaction(wait, false, func(dir *stateDir) error {
		info, err := dir.stat()
		if err != nil {
			return err
		}
		if !os.SameFile(info, handle.rootInfo) {
			return errors.New("runner pool root changed while lease was active")
		}
		snapshot, _, err := readLedger(wait, dir)
		if err != nil {
			return err
		}
		index := findRecord(snapshot.records, handle.id)
		if index < 0 {
			return fmt.Errorf("active lease %s is missing from ledger", handle.id)
		}
		if !sameRecord(snapshot.records[index], handle.record) {
			return fmt.Errorf("active lease %s was changed in the ledger", handle.id)
		}
		records := removeRecord(snapshot.records, index)
		committed, _, err = writeLedger(wait, dir, snapshot, records)
		return err
	})
	if committed {
		handle.state = leaseReleased
		err = errors.Join(err, closeFile(handle.owner, "lease owner"))
		handle.owner = nil
		handle.finalErr = err
	}
	return err
}

// Quarantine closes the owner lock without removing the reservation. It must
// be recovered explicitly after the caller verifies external cleanup.
func (l *Lease) Quarantine() error {
	if l == nil || l.handle == nil {
		return errors.New("invalid lease")
	}
	handle := l.handle
	<-handle.gate
	defer func() { handle.gate <- struct{}{} }()
	if handle.state != leaseActive {
		return handle.finalErr
	}
	handle.state = leaseQuarantined
	handle.finalErr = closeFile(handle.owner, "lease owner")
	handle.owner = nil
	return handle.finalErr
}

// ID returns the lease's opaque, non-secret identifier.
func (l *Lease) ID() string {
	if l == nil || l.handle == nil {
		return ""
	}
	return l.handle.id
}

const (
	transactionWait  = 30 * time.Second
	transactionRetry = 10 * time.Millisecond
	transactionName  = ".runnerpool.lock"
)

func (a *Allocator) transaction(ctx context.Context, nonblocking bool, fn func(*stateDir) error) (err error) {
	return a.transactionMode(ctx, nonblocking, false, func(dir *stateDir, _ func() error) error {
		return fn(dir)
	})
}

func (a *Allocator) transactionMode(ctx context.Context, nonblocking, lazySync bool, fn func(*stateDir, func() error) error) (err error) {
	if a == nil {
		return errors.New("nil runner pool allocator")
	}
	if ctx == nil {
		return errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := openStateDir(a.root)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dir.close()) }()
	var lock *os.File
	if lazySync {
		lock, err = acquireTransactionLock(ctx, dir, nonblocking)
	} else {
		lock, err = transactionLock(ctx, dir, nonblocking)
	}
	if err != nil {
		return err
	}
	if lock == nil {
		return nil
	}
	defer func() { err = errors.Join(err, closeFile(lock, "transaction lock")) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	syncTransaction := func() error { return syncTransactionLock(dir, lock) }
	return fn(dir, syncTransaction)
}

func transactionLock(ctx context.Context, dir *stateDir, nonblocking bool) (*os.File, error) {
	lock, err := acquireTransactionLock(ctx, dir, nonblocking)
	if err != nil || lock == nil {
		return lock, err
	}
	if err := syncTransactionLock(dir, lock); err != nil {
		return nil, errors.Join(err, closeFile(lock, "transaction lock"))
	}
	return lock, nil
}

func syncTransactionLock(dir *stateDir, lock *os.File) error {
	// A peer may have just created any component and not yet synced its parent.
	if err := dir.syncAncestors(); err != nil {
		return err
	}
	if err := lock.Sync(); err != nil {
		return fmt.Errorf("sync transaction lock: %w", err)
	}
	return dir.sync()
}

func acquireTransactionLock(ctx context.Context, dir *stateDir, nonblocking bool) (*os.File, error) {
	lock, err := dir.openLock(transactionName)
	if err != nil {
		return nil, fmt.Errorf("open transaction lock: %w", err)
	}
	wait, cancel := context.WithTimeout(ctx, transactionWait)
	defer cancel()
	ticker := time.NewTicker(transactionRetry)
	defer ticker.Stop()
	for {
		if err := wait.Err(); err != nil {
			return nil, errors.Join(fmt.Errorf("wait for transaction lock: %w", err), closeFile(lock, "transaction lock"))
		}
		acquired, err := filelock.Try(lock)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("acquire transaction lock: %w", err), closeFile(lock, "transaction lock"))
		}
		if acquired {
			if err := wait.Err(); err != nil {
				return nil, errors.Join(fmt.Errorf("wait for transaction lock: %w", err), closeFile(lock, "transaction lock"))
			}
			return lock, nil
		}
		if nonblocking {
			return nil, errors.Join(wait.Err(), closeFile(lock, "transaction lock"))
		}
		select {
		case <-wait.Done():
			return nil, errors.Join(fmt.Errorf("wait for transaction lock: %w", wait.Err()), closeFile(lock, "transaction lock"))
		case <-ticker.C:
		}
	}
}

func closeFile(file *os.File, what string) error {
	if file == nil {
		return fmt.Errorf("close %s: missing file", what)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close %s: %w", what, err)
	}
	return nil
}
