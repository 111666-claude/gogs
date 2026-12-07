package migrations

import (
	"gorm.io/gorm"
)

// addAttachmentSHA256AndReplacedByID adds the columns that record the digest
// of the content of an attachment and the attachment that replaces it on a
// published release.
func addAttachmentSHA256AndReplacedByID(db *gorm.DB) error {
	return addMissingColumns(db, "attachment", map[string]map[string]string{
		"sha256": {
			"sqlite":   "TEXT NULL",
			"postgres": "VARCHAR(64) NULL",
			"mysql":    "VARCHAR(64) NULL",
		},
		"replaced_by_id": {
			"sqlite":   "INTEGER NULL",
			"postgres": "BIGINT NULL",
			"mysql":    "BIGINT(20) NULL",
		},
	})
}
