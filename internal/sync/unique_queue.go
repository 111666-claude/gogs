package sync

import (
	"fmt"
)

// UniqueQueue is a queue which guarantees only one instance of the same
// identity is in the line. Instances with the same identity are discarded if
// there is already one in the line.
//
// This queue is particularly useful for preventing duplicated tasks of the
// same purpose.
type UniqueQueue struct {
	table *StatusTable
	queue chan string
}

// NewUniqueQueue initializes and returns a new UniqueQueue object.
func NewUniqueQueue(queueLength int) *UniqueQueue {
	if queueLength <= 0 {
		queueLength = 100
	}

	return &UniqueQueue{
		table: NewStatusTable(),
		queue: make(chan string, queueLength),
	}
}

// Queue returns channel of queue for retrieving instances.
func (q *UniqueQueue) Queue() <-chan string {
	return q.queue
}

// Exist returns true if an instance with given identity exists in the queue.
func (q *UniqueQueue) Exist(id any) bool {
	return q.table.IsRunning(fmt.Sprintf("%v", id))
}

// AddFunc adds new instance to the queue with a custom runnable function,
// the queue is blocked until the function exits.
func (q *UniqueQueue) AddFunc(id any, fn func()) {
	idStr := fmt.Sprintf("%v", id)
	q.table.Lock()
	if q.table.pool[idStr] {
		q.table.Unlock()
		return
	}
	q.table.pool[idStr] = true
	if fn != nil {
		fn()
	}
	q.table.Unlock()
	q.queue <- idStr
}

// Add adds new instance to the queue.
func (q *UniqueQueue) Add(id any) {
	q.AddFunc(id, nil)
}

// Remove removes instance from the queue.
func (q *UniqueQueue) Remove(id any) {
	q.table.Stop(fmt.Sprintf("%v", id))
}

// Purge drops every queued instance for which keep returns false, and returns
// how many it dropped. Entries a consumer already took are not in the channel
// anymore and are not affected. Kept entries are buffered locally and put back
// once, so each one is visited exactly once even while a consumer receives.
func (q *UniqueQueue) Purge(keep func(id string) bool) int {
	q.table.Lock()
	defer q.table.Unlock()

	kept := make([]string, 0, len(q.queue))
	dropped := 0
	for {
		select {
		case id := <-q.queue:
			if keep(id) {
				kept = append(kept, id)
				continue
			}
			delete(q.table.pool, id)
			dropped++
		default:
			// All entries fit when they were queued, and purging only removed
			// some, so putting the kept ones back never blocks.
			for _, id := range kept {
				q.queue <- id
			}
			return dropped
		}
	}
}

// Len returns how many IDs are waiting in the queue.
func (q *UniqueQueue) Len() int {
	return len(q.queue)
}
