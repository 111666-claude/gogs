package sync

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUniqueQueuePurge(t *testing.T) {
	q := NewUniqueQueue(10)
	q.Add("keep-1")
	q.Add("drop-1")
	q.Add("keep-2")
	q.Add("drop-2")

	dropped := q.Purge(func(id string) bool {
		return id != "drop-1" && id != "drop-2"
	})
	assert.Equal(t, 2, dropped)
	assert.Equal(t, 2, q.Len())
	assert.False(t, q.Exist("drop-1"))
	assert.False(t, q.Exist("drop-2"))

	// Dropped IDs can be queued again, and surviving entries are still
	// delivered.
	q.Add("drop-1")
	var got []string
	for range q.Len() {
		id := <-q.Queue()
		q.Remove(id)
		got = append(got, id)
	}
	assert.ElementsMatch(t, []string{"keep-1", "keep-2", "drop-1"}, got)
	assert.Equal(t, 0, q.Len())

	// Purging an empty queue is a no-op.
	require.Equal(t, 0, q.Purge(func(string) bool { return true }))
}

func TestUniqueQueueAddAfterRemove(t *testing.T) {
	// A fast retry re-adds an entry the consumer just removed. The add must
	// not be lost to a remove that ran between the existence check and the
	// insertion.
	q := NewUniqueQueue(10)
	for range 100 {
		q.Add("id")
		id := <-q.Queue()
		q.Remove(id)
		q.Add("id")
		require.True(t, q.Exist("id"))
	}
	id := <-q.Queue()
	q.Remove(id)
	assert.Equal(t, "id", id)
	assert.Equal(t, 0, q.Len())
}

func TestUniqueQueuePurgeWhileConsuming(t *testing.T) {
	// Purge runs while a consumer is taking entries, so it must neither block
	// on an entry the consumer stole nor requeue or duplicate the ones it keeps.
	q := NewUniqueQueue(200)
	const ids = 100
	for i := range ids {
		q.Add(i)
	}

	// A consumer takes a handful first. Each taken entry leaves the channel, so
	// Purge must not wait on it.
	const taken = 10
	for range taken {
		id := <-q.Queue()
		q.Remove(id)
	}

	dropped := q.Purge(func(id string) bool {
		// Keep the even IDs, drop the odd ones.
		n, err := strconv.Atoi(id)
		require.NoError(t, err)
		return n%2 == 0
	})

	// Whatever remains is exactly what Purge kept, and each of it is delivered
	// once.
	remaining := q.Len()
	got := make(map[string]bool, remaining)
	for range remaining {
		id := <-q.Queue()
		q.Remove(id)
		assert.False(t, got[id], "entry %s delivered twice", id)
		got[id] = true
		n, err := strconv.Atoi(id)
		require.NoError(t, err)
		assert.Zero(t, n%2, "odd entry %s survived the purge", id)
	}
	assert.Equal(t, remaining, len(got))
	assert.Equal(t, (ids-taken)-remaining, dropped, "dropped count matches the odd entries left")
	assert.Equal(t, 0, q.Len())
}
