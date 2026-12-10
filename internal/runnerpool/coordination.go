package runnerpool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/azinke/nodra/internal/filelock"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

// Coordination uses the private allocator state, but resource groups have
// independent synthetic pools: they never reserve a configured runner's budget.
type Coordination struct {
	allocator *Allocator
}

func NewCoordination(root string) (*Coordination, error) {
	allocator, err := New(root)
	if err != nil {
		return nil, err
	}
	return &Coordination{allocator: allocator}, nil
}

type coordinationLease struct{ lease *Lease }

func (lease coordinationLease) Release() error {
	err := lease.lease.Release(context.Background())
	if err != nil {
		// Retain the reservation for the existing explicit lease recovery path.
		return errors.Join(err, lease.lease.Quarantine())
	}
	return nil
}

func coordinationKey(scope, name string) string {
	hash := sha256.Sum256([]byte(scope + "\x00" + name))
	return hex.EncodeToString(hash[:])
}

func (coordination *Coordination) TryAcquireResource(ctx context.Context, scope, group string) (engine.ExternalResourceLease, bool, error) {
	if scope == "" || group == "" {
		return nil, false, errors.New("local resource group requires project scope and group")
	}
	id, err := engine.NewRunID()
	if err != nil {
		return nil, false, err
	}
	key := "resource-group:" + coordinationKey(scope, group)
	lease, available, err := coordination.allocator.TryAcquire(ctx, Request{
		Runner: key, Pool: key, Concurrency: 1,
		Capacity: Budget{CPU: 1, Memory: 1}, Reservation: Budget{CPU: 1, Memory: 1},
		RunID: id, JobID: group, Attempt: 1,
	})
	if err != nil || !available {
		return nil, available, err
	}
	return coordinationLease{lease}, true, nil
}

const coordinationLedger = ".coordination-runs.json"

type coordinatedRunRecord struct {
	ID       string `json:"id"`
	Key      string `json:"key"`
	Commit   string `json:"commit"`
	Enabled  bool   `json:"enabled"`
	Canceled bool   `json:"canceled"`
}

type coordinatedRuns struct {
	Version int                    `json:"version"`
	Runs    []coordinatedRunRecord `json:"runs"`
}

func readCoordinatedRuns(dir *stateDir) (result coordinatedRuns, err error) {
	result.Version = 1
	file, err := dir.openExisting(coordinationLedger, false)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	data, err := io.ReadAll(io.LimitReader(file, 4<<20+1))
	if err != nil {
		return result, err
	}
	if len(data) > 4<<20 {
		return result, errors.New("local coordination ledger exceeds size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return result, fmt.Errorf("decode local coordination: %w", err)
	}
	if result.Version != 1 {
		return result, errors.New("unsupported local coordination state version")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return result, errors.New("local coordination state has trailing data")
	}
	seen := make(map[string]bool)
	for _, run := range result.Runs {
		key, keyErr := hex.DecodeString(run.Key)
		if !validID(run.ID) || keyErr != nil || len(key) != sha256.Size || !validIdentity(run.Commit) || seen[run.ID] {
			return result, errors.New("invalid local coordination run record")
		}
		seen[run.ID] = true
	}
	return result, nil
}

func writeCoordinatedRuns(dir *stateDir, state coordinatedRuns) (err error) {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(data) > 4<<20 {
		return errors.New("local coordination ledger exceeds size limit")
	}
	id, err := engine.NewRunID()
	if err != nil {
		return err
	}
	name := ".coordination-stage-" + id
	file, err := dir.createFile(name)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return errors.Join(err, file.Close())
	}
	renamed := false
	defer func() {
		err = errors.Join(err, file.Close())
		if !renamed {
			err = errors.Join(err, dir.removeOwned(name, info))
		}
	}()
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := dir.rename(name, coordinationLedger, info); err != nil {
		return err
	}
	renamed = true
	return dir.sync()
}

func coordinationOwnerName(id string) string { return ".coordination-owner-" + id + ".lock" }

// RegisterRun atomically marks older active runs on the same project/ref.
// Owner locks allow crashed registrations to be pruned without signaling a PID.
func (coordination *Coordination) RegisterRun(ctx context.Context, scope string, supersession engine.SupersessionContext, policy workflow.AutoCancelPolicy, signal func(), failed func(error)) (func() error, error) {
	commit, commitErr := hex.DecodeString(supersession.Commit)
	if scope == "" || supersession.Ref == "" || commitErr != nil || len(commit) != 20 && len(commit) != 32 {
		return nil, errors.New("local supersession requires scope, ref and commit")
	}
	supersession.Commit = strings.ToLower(supersession.Commit)
	id, err := engine.NewRunID()
	if err != nil {
		return nil, err
	}
	key := coordinationKey(scope, supersession.Ref)
	var owner *os.File
	var rootInfo os.FileInfo
	err = coordination.allocator.transaction(ctx, false, func(dir *stateDir) error {
		state, err := readCoordinatedRuns(dir)
		if err != nil {
			return err
		}
		active := state.Runs[:0]
		for _, run := range state.Runs {
			probe, err := dir.openExisting(coordinationOwnerName(run.ID), true)
			if err != nil {
				return err
			}
			free, lockErr := filelock.Try(probe)
			if err := errors.Join(lockErr, probe.Close()); err != nil {
				return err
			}
			if free {
				continue
			}
			if supersession.NewCommit && run.Key == key && run.Commit != supersession.Commit && run.Enabled {
				run.Canceled = true
			}
			active = append(active, run)
		}
		state.Runs = active
		owner, err = dir.createFile(coordinationOwnerName(id))
		if err != nil {
			return err
		}
		free, err := filelock.Try(owner)
		if err != nil || !free {
			return errors.Join(err, errors.New("cannot acquire new coordination owner"))
		}
		rootInfo, err = dir.stat()
		if err != nil {
			return err
		}
		state.Runs = append(state.Runs, coordinatedRunRecord{
			ID: id, Key: key, Commit: supersession.Commit,
			Enabled: policy.OnNewCommit != "" && policy.OnNewCommit != workflow.AutoCancelNone,
		})
		return writeCoordinatedRuns(dir, state)
	})
	if err != nil {
		if owner != nil {
			err = errors.Join(err, owner.Close())
		}
		return nil, err
	}
	waitCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-waitCtx.Done():
				return
			case <-ticker.C:
				canceled := false
				err := func() (err error) {
					dir, err := openStateDir(coordination.allocator.root)
					if err != nil {
						return err
					}
					defer func() { err = errors.Join(err, dir.close()) }()
					info, err := dir.stat()
					if err != nil || !os.SameFile(info, rootInfo) {
						return errors.Join(err, errors.New("local coordination root changed"))
					}
					lock, err := dir.openExisting(transactionName, true)
					if err != nil {
						return fmt.Errorf("open transaction lock: %w", err)
					}
					defer func() { err = errors.Join(err, closeFile(lock, "transaction lock")) }()
					acquired, err := filelock.Shared(lock)
					if err != nil || !acquired {
						return err
					}
					state, err := readCoordinatedRuns(dir)
					if err != nil {
						return err
					}
					for _, run := range state.Runs {
						if run.ID == id {
							canceled = run.Canceled
							return nil
						}
					}
					return errors.New("active local coordination registration disappeared")
				}()
				if err != nil {
					if waitCtx.Err() == nil && failed != nil {
						failed(err)
					}
					return
				}
				if canceled {
					signal()
					return
				}
			}
		}
	}()
	var once sync.Once
	var closeErr error
	return func() error {
		once.Do(func() {
			cancel()
			<-done
			cleanup, stop := context.WithTimeout(context.Background(), transactionWait)
			defer stop()
			closeErr = coordination.allocator.transaction(cleanup, false, func(dir *stateDir) error {
				info, err := dir.stat()
				if err != nil || !os.SameFile(info, rootInfo) {
					return errors.Join(err, errors.New("local coordination root changed"))
				}
				state, err := readCoordinatedRuns(dir)
				if err != nil {
					return err
				}
				for index, run := range state.Runs {
					if run.ID == id {
						state.Runs = append(state.Runs[:index], state.Runs[index+1:]...)
						return writeCoordinatedRuns(dir, state)
					}
				}
				return errors.New("local coordination registration disappeared during cleanup")
			})
			closeErr = errors.Join(closeErr, owner.Close())
		})
		return closeErr
	}, nil
}
