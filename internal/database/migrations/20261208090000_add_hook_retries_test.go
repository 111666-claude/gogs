package migrations

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gogs.io/gogs/internal/dbtest"
)

// TestAddHookRetriesUpgrade builds the old-shape webhook and hook_task
// tables, as a database at schema 23 would have them, and verifies the
// migration adds the retry columns and index and backfills the lifecycle
// state from the legacy boolean flags.
func TestAddHookRetriesUpgrade(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	t.Parallel()

	db := dbtest.NewDB(t, "addHookRetriesUpgrade")

	require.NoError(t, db.Exec(`CREATE TABLE webhook (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		repo_id INTEGER, org_id INTEGER, url TEXT, content_type INTEGER, secret TEXT,
		events TEXT, is_ssl INTEGER, is_active INTEGER, hook_task_type INTEGER, meta TEXT,
		last_status INTEGER, created_unix INTEGER, updated_unix INTEGER
	)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE hook_task (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		repo_id INTEGER, hook_id INTEGER, uuid TEXT, type INTEGER, url TEXT, signature TEXT,
		payload_content TEXT, content_type INTEGER, event_type TEXT, is_ssl INTEGER,
		is_delivered INTEGER, delivered INTEGER, is_succeed INTEGER,
		request_content TEXT, response_content TEXT
	)`).Error)
	require.NoError(t, db.Exec(
		`INSERT INTO hook_task (id, is_delivered, is_succeed) VALUES (1, 1, 1), (2, 1, 0), (3, 0, 0)`,
	).Error)

	require.NoError(t, addHookRetries(db))

	assert.True(t, db.Migrator().HasColumn("webhook", "retry_max"))
	for _, column := range []string{"state", "attempts", "max_attempts", "next_retry_at", "failure_reason"} {
		assert.True(t, db.Migrator().HasColumn("hook_task", column), "hook_task.%s", column)
	}
	assert.True(t, db.Migrator().HasIndex("hook_task", hookRetryDueIndex))

	var rows []struct {
		ID            int64  `gorm:"column:id"`
		State         int    `gorm:"column:state"`
		Attempts      int    `gorm:"column:attempts"`
		MaxAttempts   int    `gorm:"column:max_attempts"`
		FailureReason string `gorm:"column:failure_reason"`
	}
	require.NoError(t, db.Raw(
		`SELECT id, state, attempts, max_attempts, failure_reason FROM hook_task ORDER BY id`,
	).Scan(&rows).Error)
	require.Len(t, rows, 3)
	assert.Equal(t, 2, rows[0].State, "a succeeded delivery is terminal success")
	assert.Equal(t, 1, rows[0].Attempts)
	assert.Equal(t, 3, rows[1].State, "a delivered failure is terminal failed")
	assert.Equal(t, 1, rows[1].Attempts)
	assert.Equal(t, "Delivery failed", rows[1].FailureReason)
	assert.Equal(t, 0, rows[2].State, "an undelivered row stays pending")

	// The migration is safe to run again.
	require.NoError(t, addHookRetries(db))
}
