package cli

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
)

type environmentLifecycle struct {
	store       *storelocal.Store
	scope       string
	runID       string
	cleanup     *storelocal.EnvironmentLease
	cleanupName string
	mu          sync.Mutex
	attempts    map[string]environmentAttempt
	timers      map[string]environmentTimer
}

type environmentTimer struct {
	generation       string
	linkedDeployment string // This run is the source for the linked stop jobs.
}

type environmentAttempt struct {
	lease *storelocal.EnvironmentLease
	op    engine.Deployment
}

func (*environmentLifecycle) SupportsEnvironmentTimers() bool { return true }

func (lifecycle *environmentLifecycle) Start(ctx context.Context, op engine.Deployment) (string, error) {
	if lifecycle.store == nil {
		return "", errors.New("environment storage is unavailable")
	}
	scope := op.Scope
	if scope == "" {
		scope = lifecycle.scope
	}
	if op.Environment.AutoStopIn > 0 && op.Environment.OnStop != "" && op.Identity.RunID != lifecycle.runID {
		return "", errors.New("automatic stop jobs require a retained top-level deployment")
	}
	var lease *storelocal.EnvironmentLease
	if lifecycle.cleanup == nil || scope != lifecycle.scope || op.Environment.Name != lifecycle.cleanupName || op.Environment.Action != "stop" {
		var err error
		lease, err = lifecycle.store.LockEnvironment(ctx, scope, op.Environment.Name)
		if err != nil {
			return "", err
		}
	}
	id := op.Identity.AttemptID()
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.attempts == nil {
		lifecycle.attempts = make(map[string]environmentAttempt)
	}
	lifecycle.attempts[id] = environmentAttempt{lease: lease, op: op}
	return id, nil
}

func (lifecycle *environmentLifecycle) Finish(_ context.Context, id string, result engine.JobResult) (resultErr error) {
	lifecycle.mu.Lock()
	attempt, exists := lifecycle.attempts[id]
	delete(lifecycle.attempts, id)
	lifecycle.mu.Unlock()
	if !exists {
		return errors.New("unknown local environment attempt")
	}
	if attempt.lease == nil {
		// The focused stop command owns the environment lease and commits its
		// state after every linked stop job and the run record have completed.
		return nil
	}
	defer func() { resultErr = errors.Join(resultErr, attempt.lease.Close()) }()
	if result.ExitCode != 0 || result.FailureKind != "" {
		return nil
	}
	if attempt.op.Environment.Action == "stop" {
		if err := attempt.lease.Remove(); err != nil {
			return err
		}
		lifecycle.updateTimer(attempt.op.Scope, storelocal.EnvironmentState{Name: attempt.op.Environment.Name})
		return nil
	}
	previous, err := attempt.lease.State()
	if err != nil {
		return err
	}
	state, changed, err := nextEnvironmentState(previous, attempt.op, lifecycle.store.Now())
	if err != nil || !changed {
		return err
	}
	if err := attempt.lease.Save(state); err != nil {
		return err
	}
	lifecycle.updateTimer(attempt.op.Scope, state)
	return nil
}

func (lifecycle *environmentLifecycle) updateTimer(scope string, state storelocal.EnvironmentState) {
	if scope != "" && scope != lifecycle.scope {
		return
	}
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if state.Deadline.IsZero() {
		delete(lifecycle.timers, state.Name)
		return
	}
	if lifecycle.timers == nil {
		lifecycle.timers = make(map[string]environmentTimer)
	}
	timer := environmentTimer{generation: state.Generation}
	if state.HasStop && state.DeploymentRun == lifecycle.runID {
		timer.linkedDeployment = state.DeploymentRun
	}
	lifecycle.timers[state.Name] = timer
}

func nextEnvironmentState(state storelocal.EnvironmentState, op engine.Deployment, now time.Time) (storelocal.EnvironmentState, bool, error) {
	env := op.Environment
	lifetime := env.AutoStopIn
	switch env.Action {
	case "", "start":
		state.DeploymentRun = op.Identity.RunID
		state.Lifetime = lifetime
		state.HasStop = env.OnStop != ""
	case "prepare", "access":
		if !env.AutoStopDisabled && lifetime == 0 {
			lifetime = state.Lifetime
		}
		if !env.AutoStopDisabled && lifetime == 0 {
			return state, false, nil
		}
	case "verify":
		if !env.AutoStopDisabled && lifetime == 0 {
			return state, false, nil
		}
	default:
		return state, false, fmt.Errorf("unrecognized environment action %q", env.Action)
	}
	if env.AutoStopDisabled {
		state.Deadline = time.Time{}
	} else if lifetime > 0 {
		state.Deadline = now.Add(lifetime)
	}
	state.Name, state.CleanupRun = env.Name, ""
	generation, err := engine.NewRunID()
	state.Generation = generation
	return state, err == nil, err
}

var errEnvironmentTimerStale = errors.New("environment timer is no longer due")

func (lifecycle *environmentLifecycle) reserveCleanup(ctx context.Context, name, generation, source string) error {
	lease, err := lifecycle.store.LockEnvironment(ctx, lifecycle.scope, name)
	if err != nil {
		return err
	}
	if generation != "" {
		state, err := lease.State()
		if err == nil && (state.Generation != generation || state.DeploymentRun != source || state.CleanupRun != "" ||
			state.Deadline.IsZero() || lifecycle.store.Now().Before(state.Deadline)) {
			err = errEnvironmentTimerStale
		}
		if err == nil {
			state.CleanupRun = lifecycle.runID
			err = lease.Save(state)
		}
		if err != nil {
			return errors.Join(err, lease.Close())
		}
	}
	lifecycle.cleanup, lifecycle.cleanupName = lease, name
	return nil
}

func (lifecycle *environmentLifecycle) finishCleanup(succeeded bool) error {
	if lifecycle.cleanup == nil {
		return nil
	}
	var err error
	if succeeded {
		err = lifecycle.cleanup.Remove()
	}
	closeErr := lifecycle.cleanup.Close()
	lifecycle.cleanup = nil
	return errors.Join(err, closeErr)
}
