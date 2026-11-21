package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

// Coordinator shares resource-group locks and explicit newer-run notifications
// among runs that use the same instance and coordination scope. An optional
// external port extends these namespaces without coupling the engine to storage.
type Coordinator struct {
	mu             sync.Mutex
	resources      map[string]*resourceState
	readyResources []string
	readyHead      int
	waiters        map[uint64]*resourceWaiter
	runs           map[string]map[uint64]coordinatedRun
	nextID         uint64
	external       ExternalCoordination
	retry          *time.Timer
}

// ExternalCoordination supplies same-project coordination outside this process.
// TryAcquireResource must not wait for a held lock or consume runner admission.
// RegisterRun signals only older runs on the same ref with a different commit.
type ExternalCoordination interface {
	TryAcquireResource(context.Context, string, string) (ExternalResourceLease, bool, error)
	RegisterRun(context.Context, string, SupersessionContext, workflow.AutoCancelPolicy, func(), func(error)) (func() error, error)
}

type ExternalResourceLease interface {
	Release() error
}

type resourceState struct {
	held    bool
	listed  bool
	waiters []*resourceWaiter
}

type resourceWaiter struct {
	id       uint64
	key      string
	scope    string
	group    string
	reserve  func() bool
	granted  func(*ResourceLease)
	canceled bool
	ctx      context.Context
	failed   func(error)
}

type coordinatedRun struct {
	commit string
	policy workflow.AutoCancelPolicy
	signal func()
}

// ResourceLease releases one resource-group reservation. Release is idempotent.
type ResourceLease struct {
	coordinator *Coordinator
	key         string
	once        sync.Once
	external    ExternalResourceLease
	err         error
}

func NewCoordinatorWithExternal(external ExternalCoordination) *Coordinator {
	coordinator := NewCoordinator()
	coordinator.external = external
	return coordinator
}

func (coordinator *Coordinator) registerRunContext(ctx context.Context, scope, ref, commit string, newCommit bool, policy workflow.AutoCancelPolicy, signal func(), failed func(error)) (func() error, error) {
	var closeExternal func() error
	if coordinator.external != nil && scope != "" && ref != "" && commit != "" {
		var err error
		closeExternal, err = coordinator.external.RegisterRun(ctx, scope, SupersessionContext{Ref: ref, Commit: commit, NewCommit: newCommit}, policy, signal, failed)
		if err != nil {
			return nil, err
		}
	}
	closeLocal := coordinator.registerRun(scope, ref, commit, newCommit, policy, signal)
	return func() error {
		closeLocal()
		if closeExternal != nil {
			return closeExternal()
		}
		return nil
	}, nil
}

func NewCoordinator() *Coordinator {
	return &Coordinator{
		resources: make(map[string]*resourceState),
		waiters:   make(map[uint64]*resourceWaiter),
		runs:      make(map[string]map[uint64]coordinatedRun),
	}
}

func (coordinator *Coordinator) registerRun(
	scope, ref, commit string,
	newCommit bool,
	policy workflow.AutoCancelPolicy,
	signal func(),
) func() {
	if scope == "" || ref == "" || commit == "" {
		return func() {}
	}
	key := scope + "\x00" + ref
	coordinator.mu.Lock()
	coordinator.nextID++
	id := coordinator.nextID
	if coordinator.runs == nil {
		coordinator.runs = make(map[string]map[uint64]coordinatedRun)
	}
	active := coordinator.runs[key]
	if active == nil {
		active = make(map[uint64]coordinatedRun)
		coordinator.runs[key] = active
	}
	var supersede []func()
	if newCommit {
		for _, run := range active {
			if run.commit == commit || run.policy.OnNewCommit == "" || run.policy.OnNewCommit == workflow.AutoCancelNone {
				continue
			}
			supersede = append(supersede, run.signal)
		}
	}
	active[id] = coordinatedRun{commit: commit, policy: policy, signal: signal}
	coordinator.mu.Unlock()

	for _, notify := range supersede {
		notify()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			coordinator.mu.Lock()
			defer coordinator.mu.Unlock()
			delete(active, id)
			if len(active) == 0 {
				delete(coordinator.runs, key)
			}
		})
	}
}

func (coordinator *Coordinator) enqueueResource(scope, group string, reserve func() bool, granted func(*ResourceLease)) uint64 {
	return coordinator.enqueueResourceContext(context.Background(), scope, group, reserve, granted, nil)
}

func (coordinator *Coordinator) enqueueResourceContext(ctx context.Context, scope, group string, reserve func() bool, granted func(*ResourceLease), failed func(error)) uint64 {
	key := scope + "\x00" + group
	coordinator.mu.Lock()
	coordinator.nextID++
	waiter := &resourceWaiter{id: coordinator.nextID, key: key, scope: scope, group: group, reserve: reserve, granted: granted, ctx: ctx, failed: failed}
	if coordinator.resources == nil {
		coordinator.resources = make(map[string]*resourceState)
	}
	if coordinator.waiters == nil {
		coordinator.waiters = make(map[uint64]*resourceWaiter)
	}
	state := coordinator.resources[key]
	if state == nil {
		state = &resourceState{}
		coordinator.resources[key] = state
	}
	state.waiters = append(state.waiters, waiter)
	coordinator.waiters[waiter.id] = waiter
	coordinator.markResourceReadyLocked(key, state)
	grant := coordinator.nextResourceGrantLocked()
	coordinator.scheduleRetryLocked()
	coordinator.mu.Unlock()
	if grant != nil {
		grant.dispatch()
	}
	return waiter.id
}

type resourceGrantDispatch struct {
	granted func(*ResourceLease)
	lease   *ResourceLease
	failed  func(error)
	err     error
}

func (grant *resourceGrantDispatch) dispatch() {
	if grant.err != nil {
		if grant.failed != nil {
			grant.failed(grant.err)
		}
		return
	}
	grant.granted(grant.lease)
}

func (coordinator *Coordinator) scheduleRetryLocked() {
	if coordinator.external != nil && len(coordinator.waiters) != 0 && coordinator.retry == nil {
		coordinator.retry = time.AfterFunc(25*time.Millisecond, func() {
			coordinator.mu.Lock()
			coordinator.retry = nil
			coordinator.mu.Unlock()
			coordinator.NotifyCapacity()
		})
	}
}

func (coordinator *Coordinator) markResourceReadyLocked(key string, state *resourceState) {
	if !state.held && len(state.waiters) > 0 && !state.listed {
		state.listed = true
		coordinator.readyResources = append(coordinator.readyResources, key)
	}
}

func (coordinator *Coordinator) nextResourceGrantLocked() *resourceGrantDispatch {
	readyCount := len(coordinator.readyResources) - coordinator.readyHead
	for attempts := 0; attempts < readyCount; attempts++ {
		key := coordinator.readyResources[coordinator.readyHead]
		coordinator.readyResources[coordinator.readyHead] = ""
		coordinator.readyHead++
		state := coordinator.resources[key]
		if state == nil {
			continue
		}
		state.listed = false
		if state.held {
			continue
		}
		for len(state.waiters) > 0 && (state.waiters[0].canceled || state.waiters[0].ctx.Err() != nil) {
			delete(coordinator.waiters, state.waiters[0].id)
			state.waiters[0] = nil
			state.waiters = state.waiters[1:]
		}
		if len(state.waiters) == 0 {
			delete(coordinator.resources, key)
			continue
		}
		waiter := state.waiters[0]
		var external ExternalResourceLease
		if coordinator.external != nil {
			var available bool
			var err error
			external, available, err = coordinator.external.TryAcquireResource(waiter.ctx, waiter.scope, waiter.group)
			if err != nil {
				state.waiters = state.waiters[1:]
				delete(coordinator.waiters, waiter.id)
				coordinator.markResourceReadyLocked(key, state)
				if len(state.waiters) == 0 {
					delete(coordinator.resources, key)
				}
				return &resourceGrantDispatch{failed: waiter.failed, err: err}
			}
			if !available {
				coordinator.markResourceReadyLocked(key, state)
				continue
			}
		}
		if !waiter.reserve() {
			if external != nil {
				if err := external.Release(); err != nil {
					state.waiters = state.waiters[1:]
					delete(coordinator.waiters, waiter.id)
					coordinator.markResourceReadyLocked(key, state)
					if len(state.waiters) == 0 {
						delete(coordinator.resources, key)
					}
					return &resourceGrantDispatch{failed: waiter.failed, err: err}
				}
			}
			coordinator.markResourceReadyLocked(key, state)
			continue
		}
		state.waiters[0] = nil
		state.waiters = state.waiters[1:]
		state.held = true
		delete(coordinator.waiters, waiter.id)
		lease := &ResourceLease{coordinator: coordinator, key: key, external: external}
		coordinator.compactReadyResourcesLocked()
		return &resourceGrantDispatch{granted: waiter.granted, lease: lease}
	}
	coordinator.compactReadyResourcesLocked()
	return nil
}

func (coordinator *Coordinator) compactReadyResourcesLocked() {
	if coordinator.readyHead == len(coordinator.readyResources) {
		coordinator.readyResources = coordinator.readyResources[:0]
		coordinator.readyHead = 0
		return
	}
	if coordinator.readyHead > 128 && coordinator.readyHead*2 >= len(coordinator.readyResources) {
		copy(coordinator.readyResources, coordinator.readyResources[coordinator.readyHead:])
		coordinator.readyResources = coordinator.readyResources[:len(coordinator.readyResources)-coordinator.readyHead]
		coordinator.readyHead = 0
	}
}

func (coordinator *Coordinator) cancelResourceWaiter(id uint64) {
	if id == 0 {
		return
	}
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	waiter := coordinator.waiters[id]
	if waiter == nil {
		return
	}
	waiter.canceled = true
	delete(coordinator.waiters, id)
	state := coordinator.resources[waiter.key]
	if state == nil {
		return
	}
	for index, queued := range state.waiters {
		if queued == waiter {
			copy(state.waiters[index:], state.waiters[index+1:])
			state.waiters[len(state.waiters)-1] = nil
			state.waiters = state.waiters[:len(state.waiters)-1]
			break
		}
	}
	if !state.held && len(state.waiters) == 0 {
		delete(coordinator.resources, waiter.key)
	}
}

// NotifyCapacity retries queued resource groups after a run frees an execution slot.
func (coordinator *Coordinator) NotifyCapacity() {
	if coordinator == nil {
		return
	}
	coordinator.mu.Lock()
	grant := coordinator.nextResourceGrantLocked()
	coordinator.scheduleRetryLocked()
	coordinator.mu.Unlock()
	if grant != nil {
		grant.dispatch()
	}
}

func (lease *ResourceLease) Release() error {
	if lease == nil || lease.coordinator == nil {
		return nil
	}
	lease.once.Do(func() {
		if lease.external != nil {
			lease.err = lease.external.Release()
		}
		coordinator := lease.coordinator
		coordinator.mu.Lock()
		state := coordinator.resources[lease.key]
		if state != nil {
			// A failed external release remains guarded by the external lease.
			// Retrying there also permits explicit orphan recovery to take effect.
			state.held = false
			if len(state.waiters) == 0 {
				delete(coordinator.resources, lease.key)
			} else {
				coordinator.markResourceReadyLocked(lease.key, state)
			}
		}
		grant := coordinator.nextResourceGrantLocked()
		coordinator.scheduleRetryLocked()
		coordinator.mu.Unlock()
		if grant != nil {
			grant.dispatch()
		}
	})
	return lease.err
}

func validateCoordinationOptions(options RunOptions) error {
	context := options.Supersession
	if context.NewCommit && (options.CoordinationScope == "" || context.Ref == "" || context.Commit == "") {
		return fmt.Errorf("new-commit supersession requires coordination scope, ref, and commit")
	}
	if (context.Ref != "" || context.Commit != "") && options.CoordinationScope == "" {
		return fmt.Errorf("supersession ref and commit require a coordination scope")
	}
	if (context.Ref == "") != (context.Commit == "") {
		return errors.New("supersession requires both ref and commit")
	}
	return nil
}
