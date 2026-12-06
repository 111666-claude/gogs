package migrations

import (
	"gorm.io/gorm"
)

// createIssueDependencyTable creates the table of "blocked by" relations
// between issues of the same repository.
func createIssueDependencyTable(db *gorm.DB) error {
	type issueDependency struct {
		ID          int64 `gorm:"primarykey"`
		RepoID      int64 `gorm:"index:IDX_issue_dependency_repo_id;not null"`
		IssueID     int64 `gorm:"uniqueIndex:UQE_issue_dependency_pair,priority:1;index:IDX_issue_dependency_issue_id;not null"`
		BlockerID   int64 `gorm:"uniqueIndex:UQE_issue_dependency_pair,priority:2;index:IDX_issue_dependency_blocker_id;not null"`
		CreatedUnix int64
	}
	if db.Migrator().HasTable(&issueDependency{}) {
		return errMigrationSkipped
	}
	return db.Migrator().CreateTable(&issueDependency{})
}
