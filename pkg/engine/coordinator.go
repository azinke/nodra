package engine

import (
	"fmt"
	"sync"

	"github.com/azinke/nodra/pkg/workflow"
)

// Coordinator shares resource-group locks and explicit newer-run notifications
// among runs that use the same instance and coordination scope.
type Coordinator struct {
	mu             sync.Mutex
	resources      map[string]*resourceState
	readyResources []string
	readyHead      int
	waiters        map[uint64]*resourceWaiter
	runs           map[string]map[uint64]coordinatedRun
	nextID         uint64
}

type resourceState struct {
	held    bool
	listed  bool
	waiters []*resourceWaiter
}

type resourceWaiter struct {
	id       uint64
	key      string
	reserve  func() bool
	granted  func(*ResourceLease)
	canceled bool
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
	return func() {
		coordinator.mu.Lock()
		defer coordinator.mu.Unlock()
		delete(active, id)
		if len(active) == 0 {
			delete(coordinator.runs, key)
		}
	}
}

func (coordinator *Coordinator) enqueueResource(scope, group string, reserve func() bool, granted func(*ResourceLease)) uint64 {
	key := scope + "\x00" + group
	coordinator.mu.Lock()
	coordinator.nextID++
	waiter := &resourceWaiter{id: coordinator.nextID, key: key, reserve: reserve, granted: granted}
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
	coordinator.mu.Unlock()
	if grant != nil {
		grant.granted(grant.lease)
	}
	return waiter.id
}

type resourceGrantDispatch struct {
	granted func(*ResourceLease)
	lease   *ResourceLease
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
		for len(state.waiters) > 0 && state.waiters[0].canceled {
			delete(coordinator.waiters, state.waiters[0].id)
			state.waiters[0] = nil
			state.waiters = state.waiters[1:]
		}
		if len(state.waiters) == 0 {
			delete(coordinator.resources, key)
			continue
		}
		waiter := state.waiters[0]
		if !waiter.reserve() {
			coordinator.markResourceReadyLocked(key, state)
			continue
		}
		state.waiters[0] = nil
		state.waiters = state.waiters[1:]
		state.held = true
		delete(coordinator.waiters, waiter.id)
		lease := &ResourceLease{coordinator: coordinator, key: key}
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
	coordinator.mu.Unlock()
	if grant != nil {
		grant.granted(grant.lease)
	}
}

func (lease *ResourceLease) Release() {
	if lease == nil || lease.coordinator == nil {
		return
	}
	lease.once.Do(func() {
		coordinator := lease.coordinator
		coordinator.mu.Lock()
		state := coordinator.resources[lease.key]
		if state != nil {
			state.held = false
			if len(state.waiters) == 0 {
				delete(coordinator.resources, lease.key)
			} else {
				coordinator.markResourceReadyLocked(lease.key, state)
			}
		}
		grant := coordinator.nextResourceGrantLocked()
		coordinator.mu.Unlock()
		if grant != nil {
			grant.granted(grant.lease)
		}
	})
}

func validateCoordinationOptions(options RunOptions) error {
	context := options.Supersession
	if context.NewCommit && (options.CoordinationScope == "" || context.Ref == "" || context.Commit == "") {
		return fmt.Errorf("new-commit supersession requires coordination scope, ref, and commit")
	}
	if (context.Ref != "" || context.Commit != "") && options.CoordinationScope == "" {
		return fmt.Errorf("supersession ref and commit require a coordination scope")
	}
	return nil
}
