package migrations

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gogs.io/gogs/internal/dbtest"
)

type mirrorWithoutSyncStatus struct {
	ID           int64 `gorm:"primaryKey"`
	RepoID       int64
	Interval     int
	EnablePrune  bool
	UpdatedUnix  int64 `gorm:"column:updated_unix"`
	NextSyncUnix int64 `gorm:"column:next_update_unix"`
}

func (*mirrorWithoutSyncStatus) TableName() string {
	return "mirror"
}

type mirrorWithSyncStatus struct {
	ID                     int64 `gorm:"primaryKey"`
	ConsecutiveFailures    int
	LastError              string
	LastSuccessfulSyncUnix int64
}

func (*mirrorWithSyncStatus) TableName() string {
	return "mirror"
}

func TestAddMirrorSyncStatus(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	t.Parallel()

	db := dbtest.NewDB(t, "addMirrorSyncStatus", new(mirrorWithoutSyncStatus))
	err := db.Create(&mirrorWithoutSyncStatus{ID: 1, RepoID: 1, Interval: 8, EnablePrune: true}).Error
	require.NoError(t, err)
	for _, column := range []string{"ConsecutiveFailures", "LastError", "LastSuccessfulSyncUnix"} {
		assert.False(t, db.Migrator().HasColumn(&mirrorWithSyncStatus{}, column))
	}

	err = addMirrorSyncStatus(db)
	require.NoError(t, err)
	for _, column := range []string{"ConsecutiveFailures", "LastError", "LastSuccessfulSyncUnix"} {
		assert.True(t, db.Migrator().HasColumn(&mirrorWithSyncStatus{}, column))
	}

	// Existing rows get the zero values, so they read as never failed.
	var got mirrorWithSyncStatus
	err = db.Where("id = ?", 1).First(&got).Error
	require.NoError(t, err)
	assert.Equal(t, mirrorWithSyncStatus{ID: 1}, got)

	// Re-run should be skipped.
	err = addMirrorSyncStatus(db)
	require.Equal(t, errMigrationSkipped, err)
}
