package migrations

import (
	"gorm.io/gorm"
)

// addIssueIsConfidential adds the flag that marks an issue as a confidential
// security report. Confidential issues are visible only to their poster and to
// users with write access to the repository.
func addIssueIsConfidential(db *gorm.DB) error {
	if db.Migrator().HasColumn("issue", "is_confidential") {
		return errMigrationSkipped
	}
	column := quote(db, "is_confidential")
	switch db.Name() {
	case "sqlite":
		// GORM declares bool columns as numeric on SQLite.
		return db.Exec("ALTER TABLE " + quote(db, "issue") + " ADD COLUMN " + column + " INTEGER NOT NULL DEFAULT 0").Error
	case "mysql":
		return db.Exec("ALTER TABLE " + quote(db, "issue") + " ADD COLUMN " + column + " TINYINT(1) NOT NULL DEFAULT 0").Error
	default:
		return db.Exec("ALTER TABLE " + quote(db, "issue") + " ADD COLUMN " + column + " BOOLEAN NOT NULL DEFAULT FALSE").Error
	}
}
