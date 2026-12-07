package migrations

import (
	"github.com/cockroachdb/errors"
	"gorm.io/gorm"
)

// Hook task lifecycle states used by the backfill, mirrored from the database
// package so the migration does not import it (the database package imports
// this package).
const (
	hookTaskStateSucceeded = 2
	hookTaskStateFailed    = 3
)

// hookRetryDueIndex is the index the retry sweep uses to find deliveries
// whose backoff has elapsed.
const hookRetryDueIndex = "IDX_hook_task_retry_due"

// addHookRetries adds per-webhook retry configuration and the lifecycle
// columns that drive bounded automatic retries, then backfills the state of
// deliveries recorded before retries existed.
func addHookRetries(db *gorm.DB) error {
	if err := addMissingColumns(db, "webhook", map[string]map[string]string{
		"retry_max": {
			"sqlite":   "INTEGER NOT NULL DEFAULT 0",
			"postgres": "INTEGER NOT NULL DEFAULT 0",
			"mysql":    "INT NOT NULL DEFAULT 0",
		},
	}); err != nil && !errors.Is(err, errMigrationSkipped) {
		return errors.Wrap(err, "add webhook.retry_max")
	}

	if err := addMissingColumns(db, "hook_task", map[string]map[string]string{
		"state": {
			"sqlite":   "INTEGER NOT NULL DEFAULT 0",
			"postgres": "INTEGER NOT NULL DEFAULT 0",
			"mysql":    "INT NOT NULL DEFAULT 0",
		},
		"attempts": {
			"sqlite":   "INTEGER NOT NULL DEFAULT 0",
			"postgres": "INTEGER NOT NULL DEFAULT 0",
			"mysql":    "INT NOT NULL DEFAULT 0",
		},
		"max_attempts": {
			"sqlite":   "INTEGER NOT NULL DEFAULT 0",
			"postgres": "INTEGER NOT NULL DEFAULT 0",
			"mysql":    "INT NOT NULL DEFAULT 0",
		},
		"next_retry_at": {
			"sqlite":   "INTEGER NOT NULL DEFAULT 0",
			"postgres": "BIGINT NOT NULL DEFAULT 0",
			"mysql":    "BIGINT(20) NOT NULL DEFAULT 0",
		},
		"failure_reason": {
			"sqlite":   "TEXT",
			"postgres": "TEXT",
			"mysql":    "TEXT",
		},
	}); err != nil && !errors.Is(err, errMigrationSkipped) {
		return errors.Wrap(err, "add hook_task retry columns")
	}

	// Rows created before this migration only have the boolean outcome flags.
	// A successful delivery is terminal success, a delivered failure is
	// terminal failed (there was no automatic retry), and an undelivered row
	// stays pending for the startup sweep.
	if err := db.Exec(
		"UPDATE hook_task SET state = ?, attempts = 1, max_attempts = 1 WHERE is_succeed = ?",
		hookTaskStateSucceeded, true,
	).Error; err != nil {
		return errors.Wrap(err, "backfill succeeded hook tasks")
	}
	if err := db.Exec(
		"UPDATE hook_task SET state = ?, attempts = 1, max_attempts = 1, failure_reason = ? WHERE is_succeed = ? AND is_delivered = ?",
		hookTaskStateFailed, "Delivery failed", false, true,
	).Error; err != nil {
		return errors.Wrap(err, "backfill failed hook tasks")
	}

	if db.Migrator().HasIndex("hook_task", hookRetryDueIndex) {
		return nil
	}
	if err := db.Exec("CREATE INDEX " + quote(db, hookRetryDueIndex) + " ON " + quote(db, "hook_task") +
		" (" + quote(db, "state") + ", " + quote(db, "next_retry_at") + ")").Error; err != nil {
		return errors.Wrap(err, "create hook_task retry due index")
	}
	return nil
}
