package engine

import (
	"container/heap"
	"context"
	"sync"
	"time"
)

type delayedJob struct {
	id      string
	startAt time.Time
}

type delayQueue []delayedJob

func (queue delayQueue) Len() int           { return len(queue) }
func (queue delayQueue) Less(i, j int) bool { return queue[i].startAt.Before(queue[j].startAt) }
func (queue delayQueue) Swap(i, j int)      { queue[i], queue[j] = queue[j], queue[i] }
func (queue *delayQueue) Push(value any)    { *queue = append(*queue, value.(delayedJob)) }
func (queue *delayQueue) Pop() any {
	old := *queue
	last := len(old) - 1
	value := old[last]
	old[last] = delayedJob{}
	*queue = old[:last]
	return value
}

type slotCounter struct {
	mu          sync.Mutex
	limit       int
	used        int
	coordinator *Coordinator
}

type slotReservation struct {
	counter *slotCounter
	once    sync.Once
}

func (counter *slotCounter) reserve() *slotReservation {
	counter.mu.Lock()
	defer counter.mu.Unlock()
	if counter.used >= counter.limit {
		return nil
	}
	counter.used++
	return &slotReservation{counter: counter}
}

func (counter *slotCounter) count() int {
	counter.mu.Lock()
	defer counter.mu.Unlock()
	return counter.used
}

func (reservation *slotReservation) release() {
	if reservation == nil || reservation.counter == nil {
		return
	}
	reservation.once.Do(func() {
		counter := reservation.counter
		counter.mu.Lock()
		counter.used--
		counter.mu.Unlock()
		counter.coordinator.NotifyCapacity()
	})
}

type runnerAdmission struct {
	jobID   string
	runner  string
	slot    *slotReservation
	release func(bool) error
	lease   *ResourceLease
	err     error
}

func (e *engine) admitJob(ctx context.Context, planned PlannedJob, identity JobIdentity, root *rootExecution, slots *slotCounter, initial *slotReservation, probed func()) runnerAdmission {
	admission := runnerAdmission{jobID: identity.JobID}
	defer probed()
	defer func() {
		if initial != nil {
			initial.release()
		}
	}()
	reserve := func() *slotReservation {
		if initial != nil {
			slot := initial
			initial = nil
			return slot
		}
		return slots.reserve()
	}
	if planned.job.Trigger == nil && planned.job.PipelineStatus == nil && planned.runner != "" {
		reserveRunner := func() func() {
			admission.slot = reserve()
			if admission.slot == nil {
				return nil
			}
			return admission.slot.release
		}
		admission.runner, admission.release, admission.err = e.acquireRunnerWithSlot(ctx, planned.candidates, identity, root, reserveRunner, probed)
		if admission.err != nil {
			admission.slot = nil
		}
		return admission
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			admission.err = err
			return admission
		}
		slot := reserve()
		if slot != nil {
			if planned.job.Trigger != nil || planned.job.PipelineStatus != nil {
				admission.slot = slot
				return admission
			}
			select {
			case root.slots <- struct{}{}:
				admission.slot = slot
				admission.release = func(bool) error {
					<-root.slots
					return nil
				}
				return admission
			default:
				slot.release()
			}
		}
		probed()
		select {
		case <-ctx.Done():
			admission.err = ctx.Err()
			return admission
		case <-ticker.C:
		}
	}
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) NewTimer(delay time.Duration) Timer {
	return systemTimer{Timer: time.NewTimer(delay)}
}

type systemTimer struct {
	*time.Timer
}

func (timer systemTimer) C() <-chan time.Time { return timer.Timer.C }

func promoteDue(queue *delayQueue, now time.Time, ready func(string)) {
	for queue.Len() > 0 && !(*queue)[0].startAt.After(now) {
		item := heap.Pop(queue).(delayedJob)
		ready(item.id)
	}
}
