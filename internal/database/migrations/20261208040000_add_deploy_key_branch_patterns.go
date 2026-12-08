package migrations

import (
	"gorm.io/gorm"
)

// addDeployKeyBranchPatterns adds the optional branch scope of a deploy key.
// An empty value keeps the key read-only for pushes; newline-separated glob
// patterns name the branches the key may push to.
func addDeployKeyBranchPatterns(db *gorm.DB) error {
	return addMissingColumns(db, "deploy_key", map[string]map[string]string{
		"branch_patterns": {
			"sqlite":   "TEXT NOT NULL DEFAULT ''",
			"postgres": "TEXT NOT NULL DEFAULT ''",
			// MySQL and MariaDB reject a literal default on TEXT columns in
			// older versions, so use a bounded varchar which supports defaults
			// on every supported version.
			"mysql": "VARCHAR(4096) NOT NULL DEFAULT ''",
		},
	})
}
