package database

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newMigrationScenario builds one repository with an old open milestone and a
// successor, two open issues, one closed issue and one open pull request on the
// old milestone. It returns the stores and the created rows.
func newMigrationScenario(t *testing.T, ctx context.Context, s *MilestonesStore, ownerName string) (
	repo *Repository,
	oldMilestone, targetMilestone *Milestone,
	open1, open2, closed1, pull1 *Issue,
) {
	t.Helper()
	repo = newTestMilestoneRepo(t, ctx, s, ownerName)
	oldMilestone = newTestMilestone(t, ctx, s, repo.ID, "2026 Q3", false)
	targetMilestone = newTestMilestone(t, ctx, s, repo.ID, "2026 Q4", false)

	open1 = newTestMilestoneIssue(t, s, repo.ID, 1, oldMilestone.ID, false, false)
	open2 = newTestMilestoneIssue(t, s, repo.ID, 2, oldMilestone.ID, false, false)
	closed1 = newTestMilestoneIssue(t, s, repo.ID, 3, oldMilestone.ID, true, false)
	pull1 = newTestMilestoneIssue(t, s, repo.ID, 4, oldMilestone.ID, false, true)

	for _, issue := range []*Issue{open1, open2} {
		require.NoError(t, s.db.Create(&IssueUser{
			UserID:      repo.OwnerID,
			IssueID:     issue.ID,
			RepoID:      repo.ID,
			MilestoneID: oldMilestone.ID,
		}).Error)
	}
	// The tracker counters count the three ordinary issues.
	require.NoError(t, s.db.Model(oldMilestone).Updates(map[string]any{
		"num_issues":        3,
		"num_closed_issues": 1,
	}).Error)
	return repo, oldMilestone, targetMilestone, open1, open2, closed1, pull1
}

func migrationIssueMilestone(t *testing.T, s *MilestonesStore, issueID int64) Issue {
	t.Helper()
	var got Issue
	require.NoError(t, s.db.First(&got, issueID).Error)
	return got
}

func TestMilestoneMigrationPreviewSet(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	t.Parallel()

	ctx := context.Background()
	s := &MilestonesStore{db: newTestDB(t, "MilestoneMigrationPreview")}
	_, oldM, targetM, open1, open2, closed1, pull1 := newMigrationScenario(t, ctx, s, "mm-preview")

	preview, err := s.PreviewMigration(ctx, oldM.RepoID, oldM.ID, targetM.ID)
	require.NoError(t, err)
	assert.Equal(t, oldM.ID, preview.OldMilestoneID)
	assert.Equal(t, targetM.ID, preview.TargetMilestoneID)
	assert.Equal(t, oldM.Name, preview.OldMilestoneName)
	assert.Equal(t, targetM.Name, preview.TargetMilestoneName)
	require.Len(t, preview.Issues, 2, "preview lists only the open ordinary issues")
	assert.Equal(t, []int64{open1.ID, open2.ID}, []int64{preview.Issues[0].ID, preview.Issues[1].ID})
	assert.Equal(t, []int64{1, 2}, []int64{preview.Issues[0].Index, preview.Issues[1].Index})
	assert.Equal(t, 2, preview.OpenIssueCount)
	assert.Equal(t, 1, preview.ClosedIssueCount)
	assert.NotEmpty(t, preview.Version)
	// The token is stable while the set is unchanged.
	again, err := s.PreviewMigration(ctx, oldM.RepoID, oldM.ID, targetM.ID)
	require.NoError(t, err)
	assert.Equal(t, preview.Version, again.Version)

	// The closed issue and the pull request are not part of the move set.
	previewIDs := make([]int64, 0, len(preview.Issues))
	for _, issue := range preview.Issues {
		previewIDs = append(previewIDs, issue.ID)
	}
	assert.NotContains(t, previewIDs, closed1.ID)
	assert.NotContains(t, previewIDs, pull1.ID)

	// A successor of another repository does not resolve.
	otherRepo := newTestMilestoneRepo(t, ctx, s, "mm-preview-other")
	otherM := newTestMilestone(t, ctx, s, otherRepo.ID, "other", false)
	_, err = s.PreviewMigration(ctx, oldM.RepoID, oldM.ID, otherM.ID)
	assert.True(t, IsErrMilestoneNotExist(err), "got %v", err)

	// The successor must differ from the old milestone.
	_, err = s.PreviewMigration(ctx, oldM.RepoID, oldM.ID, oldM.ID)
	assert.True(t, IsErrMilestoneMigrationInvalid(err), "got %v", err)
}

func TestMilestoneMigrationConcurrentChangeConflict(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	t.Parallel()

	ctx := context.Background()
	s := &MilestonesStore{db: newTestDB(t, "MilestoneMigrationConflict")}
	repo, oldM, targetM, open1, open2, closed1, _ := newMigrationScenario(t, ctx, s, "mm-conflict")

	preview, err := s.PreviewMigration(ctx, repo.ID, oldM.ID, targetM.ID)
	require.NoError(t, err)
	require.Len(t, preview.Issues, 2)

	// One concurrent change after the preview: the first open issue is closed
	// by another actor before the confirmation arrives.
	require.NoError(t, s.db.Model(new(Issue)).Where("id = ?", open1.ID).Update("is_closed", true).Error)

	_, err = s.ConfirmMigration(ctx, repo.ID, oldM.ID, targetM.ID, preview.Version)
	var conflict *ErrMilestoneMigrationConflict
	require.True(t, errors.As(err, &conflict), "expected conflict, got %v", err)
	require.NotNil(t, conflict.Preview)
	require.Len(t, conflict.Preview.Issues, 1, "conflict preview reflects the remaining open issue")
	assert.Equal(t, open2.ID, conflict.Preview.Issues[0].ID)
	assert.NotEqual(t, preview.Version, conflict.Preview.Version)

	// No partial migration: every issue stays on the old milestone, the
	// concurrent close is kept, and the old milestone stays open.
	assert.Equal(t, oldM.ID, migrationIssueMilestone(t, s, open1.ID).MilestoneID)
	assert.True(t, migrationIssueMilestone(t, s, open1.ID).IsClosed)
	assert.Equal(t, oldM.ID, migrationIssueMilestone(t, s, open2.ID).MilestoneID)
	assert.False(t, migrationIssueMilestone(t, s, open2.ID).IsClosed)
	assert.Equal(t, oldM.ID, migrationIssueMilestone(t, s, closed1.ID).MilestoneID)
	assert.True(t, migrationIssueMilestone(t, s, closed1.ID).IsClosed)

	oldGot, err := s.GetByID(ctx, repo.ID, oldM.ID)
	require.NoError(t, err)
	assert.False(t, oldGot.IsClosed)
	assert.Zero(t, oldGot.ClosedDateUnix)
	targetGot, err := s.GetByID(ctx, repo.ID, targetM.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, targetGot.NumIssues)

	var userMilestones []int64
	require.NoError(t, s.db.Model(new(IssueUser)).Order("id").Pluck("milestone_id", &userMilestones).Error)
	assert.Equal(t, []int64{oldM.ID, oldM.ID}, userMilestones)

	// A confirmation without a version is rejected before any work.
	_, err = s.ConfirmMigration(ctx, repo.ID, oldM.ID, targetM.ID, "  ")
	assert.True(t, IsErrMilestoneMigrationInvalid(err), "got %v", err)
}

func TestMilestoneMigrationConfirmAndDuplicate(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	t.Parallel()

	ctx := context.Background()
	s := &MilestonesStore{db: newTestDB(t, "MilestoneMigrationConfirm")}
	repo, oldM, targetM, open1, open2, closed1, pull1 := newMigrationScenario(t, ctx, s, "mm-confirm")

	preview, err := s.PreviewMigration(ctx, repo.ID, oldM.ID, targetM.ID)
	require.NoError(t, err)
	require.Len(t, preview.Issues, 2)

	result, err := s.ConfirmMigration(ctx, repo.ID, oldM.ID, targetM.ID, preview.Version)
	require.NoError(t, err)
	assert.Equal(t, []int64{open1.ID, open2.ID}, result.MovedIssueIDs)
	assert.Equal(t, []int64{1, 2}, result.IssueIndexes)

	// The two open issues moved to the successor; the closed issue and the
	// pull request stay with the closed old milestone.
	assert.Equal(t, targetM.ID, migrationIssueMilestone(t, s, open1.ID).MilestoneID)
	assert.Equal(t, targetM.ID, migrationIssueMilestone(t, s, open2.ID).MilestoneID)
	assert.Equal(t, oldM.ID, migrationIssueMilestone(t, s, closed1.ID).MilestoneID)
	assert.Equal(t, oldM.ID, migrationIssueMilestone(t, s, pull1.ID).MilestoneID)

	// The issue_user mirror follows the moves.
	var issueUsers []IssueUser
	require.NoError(t, s.db.Order("id").Find(&issueUsers).Error)
	require.Len(t, issueUsers, 2)
	assert.Equal(t, targetM.ID, issueUsers[0].MilestoneID)
	assert.Equal(t, targetM.ID, issueUsers[1].MilestoneID)

	// The old milestone is closed and the counters moved atomically.
	oldGot, err := s.GetByID(ctx, repo.ID, oldM.ID)
	require.NoError(t, err)
	assert.True(t, oldGot.IsClosed)
	assert.NotZero(t, oldGot.ClosedDateUnix)
	assert.Equal(t, []int{1, 1}, []int{oldGot.NumIssues, oldGot.NumClosedIssues})
	assert.Equal(t, 100, oldGot.Completeness)
	targetGot, err := s.GetByID(ctx, repo.ID, targetM.ID)
	require.NoError(t, err)
	assert.False(t, targetGot.IsClosed)
	assert.Equal(t, []int{2, 0}, []int{targetGot.NumIssues, targetGot.NumClosedIssues})
	assert.Equal(t, 0, targetGot.Completeness)

	// Repository milestone counters reflect one closed milestone.
	repoGot, err := newReposStore(s.db).GetByID(ctx, repo.ID)
	require.NoError(t, err)
	assert.Equal(t, []int{2, 1}, []int{repoGot.NumMilestones, repoGot.NumClosedMilestones})

	// Repeating the identical confirmation is a version conflict after the
	// migration, and changes nothing further.
	_, err = s.ConfirmMigration(ctx, repo.ID, oldM.ID, targetM.ID, preview.Version)
	assert.True(t, IsErrMilestoneMigrationConflict(err), "got %v", err)
	assert.Equal(t, targetM.ID, migrationIssueMilestone(t, s, open1.ID).MilestoneID)
	assert.Equal(t, targetM.ID, migrationIssueMilestone(t, s, open2.ID).MilestoneID)
	oldGotAgain, err := s.GetByID(ctx, repo.ID, oldM.ID)
	require.NoError(t, err)
	assert.True(t, oldGotAgain.IsClosed)
	assert.Equal(t, oldGot.ClosedDateUnix, oldGotAgain.ClosedDateUnix, "a rejected repeat must not change the closed date")
}
