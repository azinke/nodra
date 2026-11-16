package engine

import (
	"container/heap"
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
