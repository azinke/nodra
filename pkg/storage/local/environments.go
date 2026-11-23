package local

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/filelock"
	"github.com/azinke/nodra/internal/privatefs"
	"github.com/azinke/nodra/pkg/workflow"
)

const environmentDirectory = "environments"

// EnvironmentState retains only the identity and scheduling data required to
// find a trusted deployment result. It contains no executable configuration.
type EnvironmentState struct {
	Name          string        `json:"name"`
	Generation    string        `json:"generation"`
	DeploymentRun string        `json:"deployment_run,omitempty"`
	HasStop       bool          `json:"has_stop,omitempty"`
	Lifetime      time.Duration `json:"lifetime_ns,omitempty"`
	Deadline      time.Time     `json:"deadline,omitzero"`
	CleanupRun    string        `json:"cleanup_run,omitempty"`
}

type EnvironmentLease struct {
	store *Store
	file  *os.File
	state string
	name  string
}

func environmentScope(scope string) string {
	return filepath.Join(environmentDirectory, fmt.Sprintf("%x", sha256.Sum256([]byte(scope))))
}

func environmentKey(name string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
}

// LockEnvironment serializes actions that affect one environment across CLI
// processes. The caller holds the lease while performing external effects.
func (store *Store) LockEnvironment(ctx context.Context, scope, name string) (*EnvironmentLease, error) {
	if scope == "" || !validEnvironmentName(name) {
		return nil, errors.New("environment scope and a bounded NUL-free name are required")
	}
	directory := environmentScope(scope)
	for _, path := range []string{environmentDirectory, directory} {
		if err := store.directory(path); err != nil {
			return nil, err
		}
	}
	base := filepath.Join(directory, environmentKey(name))
	file, err := store.open(base+".lock", os.O_RDWR, false)
	if errors.Is(err, os.ErrNotExist) {
		file, err = store.root.OpenFile(base+".lock", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if errors.Is(err, os.ErrExist) {
			file, err = store.open(base+".lock", os.O_RDWR, false)
		}
	}
	if err != nil {
		return nil, err
	}
	if err := privatefs.Check(file, false); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		held, err := filelock.Try(file)
		if err != nil {
			return nil, errors.Join(err, file.Close())
		}
		if held {
			return &EnvironmentLease{store: store, file: file, state: base + ".json", name: name}, nil
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return nil, errors.Join(ctx.Err(), file.Close())
}

func (lease *EnvironmentLease) Close() error { return lease.file.Close() }

func (lease *EnvironmentLease) State() (EnvironmentState, error) {
	state, err := lease.store.environmentState(lease.state)
	if errors.Is(err, os.ErrNotExist) {
		return EnvironmentState{}, nil
	}
	if err == nil && state.Name != lease.name {
		err = errors.New("environment state identity mismatch")
	}
	return state, err
}

func (lease *EnvironmentLease) Save(state EnvironmentState) error {
	if state.Name != lease.name || !validEnvironmentState(state) {
		return errors.New("invalid environment state")
	}
	return lease.store.writePrivateState(lease.state, state, true)
}

func (store *Store) writePrivateState(destination string, value any, durable bool) error {
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	temporary := filepath.Join(filepath.Dir(destination), fmt.Sprintf(".state-%x", nonce))
	file, err := store.root.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer store.root.Remove(temporary)
	err = json.NewEncoder(file).Encode(value)
	if err == nil && durable {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if durable {
		return store.publish(temporary, destination)
	}
	return store.root.Rename(temporary, destination)
}

func (lease *EnvironmentLease) Remove() error {
	err := lease.store.root.Remove(lease.state)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || runtime.GOOS == "windows" {
		return err
	}
	directory, err := lease.store.open(filepath.Dir(lease.state), os.O_RDONLY, true)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

// Environments reads the current environment states of a single workspace.
// Mutating operations must subsequently recheck a state under its lease.
func (store *Store) Environments(scope string) ([]EnvironmentState, error) {
	directory := environmentScope(scope)
	entries, err := store.entries(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var states []EnvironmentState
	for _, entry := range entries {
		digest, found := strings.CutSuffix(entry.Name(), ".json")
		if !found || !validHex(digest, sha256.Size*2) {
			continue
		}
		state, err := store.environmentState(filepath.Join(directory, entry.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if environmentKey(state.Name) != digest {
			return nil, errors.New("environment state identity mismatch")
		}
		states = append(states, state)
	}
	return states, nil
}

func (store *Store) environmentState(name string) (EnvironmentState, error) {
	var state EnvironmentState
	file, err := store.open(name, os.O_RDONLY, false)
	if err != nil {
		return state, err
	}
	data, err := io.ReadAll(io.LimitReader(file, maxRecordBytes+1))
	if err := errors.Join(err, file.Close()); err != nil {
		return state, err
	}
	if len(data) > maxRecordBytes {
		return state, errors.New("environment state exceeds size limit")
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, err
	}
	if !validEnvironmentState(state) {
		return state, errors.New("invalid environment state")
	}
	return state, nil
}

func validEnvironmentState(state EnvironmentState) bool {
	return validEnvironmentName(state.Name) && workflow.ValidRunID(state.Generation) && state.Lifetime >= 0 &&
		(state.DeploymentRun == "" || workflow.ValidRunID(state.DeploymentRun)) &&
		(!state.HasStop || state.DeploymentRun != "") &&
		(state.CleanupRun == "" || workflow.ValidRunID(state.CleanupRun))
}

func validEnvironmentName(name string) bool {
	return strings.TrimSpace(name) != "" && !strings.ContainsRune(name, 0) && len(name) <= maxRecordBytes/8
}
