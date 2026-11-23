package local

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/azinke/nodra/internal/filelock"
	"github.com/azinke/nodra/internal/privatefs"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/workflow"
)

const controlDirectory = "active"

// RunControl holds a private lease for a detached run. Requests are accepted
// only while the worker owns its lease. No process ID is published or trusted.
type RunControl struct {
	store        *Store
	id           string
	lease        *os.File
	approvalJobs map[string]string
}

func (store *Store) BeginRunControl(id string, manualJobs []string) (*RunControl, error) {
	if !workflow.ValidRunID(id) {
		return nil, storage.ErrInvalidID
	}
	if err := store.directory(controlDirectory); err != nil {
		return nil, err
	}
	name := controlPath(id, "")
	if err := store.root.Mkdir(name, 0700); err != nil {
		return nil, err
	}
	lease, err := store.root.OpenFile(controlPath(id, "lease"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, errors.Join(err, store.root.Remove(name))
	}
	control := &RunControl{store: store, id: id, lease: lease, approvalJobs: make(map[string]string, len(manualJobs))}
	for _, job := range manualJobs {
		control.approvalJobs[approvalRequest(job)] = job
	}
	if err := privatefs.Check(lease, false); err != nil {
		return nil, errors.Join(err, control.Close())
	}
	held, err := filelock.Try(lease)
	if err != nil || !held {
		return nil, errors.Join(err, errors.New("could not claim detached run lease"), control.Close())
	}
	ready, err := store.root.OpenFile(controlPath(id, "ready"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, errors.Join(err, control.Close())
	}
	if err := ready.Close(); err != nil {
		return nil, errors.Join(err, control.Close())
	}
	return control, nil
}

func controlPath(id, entry string) string {
	return filepath.Join(controlDirectory, id, entry)
}

func approvalRequest(job string) string {
	return fmt.Sprintf("approve-%x", sha256.Sum256([]byte(job)))
}

func approvalReceipt(job string) string {
	return fmt.Sprintf("approved-%x", sha256.Sum256([]byte(job)))
}

// ConfirmApproval acknowledges an approval accepted by the engine.
func (control *RunControl) ConfirmApproval(job string) error {
	return control.store.requestRunControl(control.id, approvalReceipt(job))
}

// ApprovalConfirmed checks a receipt while the worker control is active.
func (store *Store) ApprovalConfirmed(id, job string) (bool, error) {
	if !workflow.ValidRunID(id) {
		return false, storage.ErrInvalidID
	}
	file, err := store.open(controlPath(id, approvalReceipt(job)), os.O_RDONLY, false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, file.Close()
}

// Canceled reports whether a controller has requested cancellation.
func (control *RunControl) Canceled() (bool, error) {
	marker, err := control.store.open(controlPath(control.id, "cancel"), os.O_RDONLY, false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, marker.Close()
}

// Approvals returns newly requested approvals for this run's registered jobs.
func (control *RunControl) Approvals() ([]string, error) {
	if len(control.approvalJobs) == 0 {
		return nil, nil
	}
	entries, err := control.store.entries(controlPath(control.id, ""))
	if err != nil {
		return nil, err
	}
	var approved []string
	for _, entry := range entries {
		job, found := control.approvalJobs[entry.Name()]
		if !found {
			continue
		}
		marker, err := control.store.open(controlPath(control.id, entry.Name()), os.O_RDONLY, false)
		if err != nil {
			return nil, err
		}
		if err := marker.Close(); err != nil {
			return nil, err
		}
		delete(control.approvalJobs, entry.Name())
		approved = append(approved, job)
	}
	return approved, nil
}

// Close retires the request address before releasing the worker's lease.
func (control *RunControl) Close() error {
	retired := controlPath("."+control.id, "")
	if err := control.store.root.Rename(controlPath(control.id, ""), retired); err != nil {
		return errors.Join(err, control.lease.Close())
	}
	return errors.Join(control.lease.Close(), control.store.root.RemoveAll(retired))
}

// ActiveRuns lists only workers that currently hold a live lease. An expired
// worker's lease cannot be reacquired or used to target a different process.
func (store *Store) ActiveRuns() ([]string, error) {
	entries, err := store.entries(controlDirectory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var runs []string
	for _, entry := range entries {
		if !entry.IsDir() || !workflow.ValidRunID(entry.Name()) {
			continue
		}
		ready, err := store.open(controlPath(entry.Name(), "ready"), os.O_RDONLY, false)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := ready.Close(); err != nil {
			return nil, err
		}
		lease, err := store.open(controlPath(entry.Name(), "lease"), os.O_RDWR, false)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		unclaimed, err := filelock.Try(lease)
		if err := errors.Join(err, lease.Close()); err != nil {
			return nil, err
		}
		if !unclaimed {
			runs = append(runs, entry.Name())
		}
	}
	sort.Strings(runs)
	return runs, nil
}

// CancelRun requests normal engine cancellation for one active detached run.
func (store *Store) CancelRun(prefix string) (string, error) {
	id, err := store.ActiveRun(prefix)
	if err != nil {
		return "", err
	}
	return id, store.requestRunControl(id, "cancel")
}

// ActiveRun resolves an unambiguous active run ID or prefix.
func (store *Store) ActiveRun(prefix string) (string, error) {
	if len(prefix) > 32 || !validHex(prefix, 2) {
		return "", storage.ErrInvalidID
	}
	runs, err := store.ActiveRuns()
	if err != nil {
		return "", err
	}
	var resolved string
	for _, id := range runs {
		if strings.HasPrefix(id, prefix) {
			if resolved != "" {
				return "", storage.ErrAmbiguous
			}
			resolved = id
		}
	}
	if resolved == "" {
		return "", storage.ErrNotFound
	}
	return resolved, nil
}

// ApproveRun requests approval of a manual job in an active run.
func (store *Store) ApproveRun(id, job string) error {
	if !workflow.ValidRunID(id) {
		return storage.ErrInvalidID
	}
	if _, err := store.ActiveRun(id); err != nil {
		return err
	}
	return store.requestRunControl(id, approvalRequest(job))
}

func (store *Store) requestRunControl(id, request string) error {
	marker, err := store.root.OpenFile(controlPath(id, request), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return storage.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("send request to detached run: %w", err)
	}
	return marker.Close()
}
