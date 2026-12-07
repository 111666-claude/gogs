package migrations

import (
	"gorm.io/gorm"
)

// addMirrorSyncStatus adds the columns that persist how mirror syncs are
// doing: the count of consecutive failures, the public category of the last
// one and the time of the last successful sync.
func addMirrorSyncStatus(db *gorm.DB) error {
	return addMissingColumns(db, "mirror", map[string]map[string]string{
		"consecutive_failures": {
			"sqlite":   "INTEGER DEFAULT 0 NOT NULL",
			"postgres": "INTEGER DEFAULT 0 NOT NULL",
			"mysql":    "INTEGER DEFAULT 0 NOT NULL",
		},
		"last_error": {
			"sqlite":   "TEXT DEFAULT '' NOT NULL",
			"postgres": "VARCHAR(191) DEFAULT '' NOT NULL",
			"mysql":    "VARCHAR(191) DEFAULT '' NOT NULL",
		},
		"last_successful_sync_unix": {
			"sqlite":   "INTEGER DEFAULT 0 NOT NULL",
			"postgres": "BIGINT DEFAULT 0 NOT NULL",
			"mysql":    "BIGINT DEFAULT 0 NOT NULL",
		},
	})
}
