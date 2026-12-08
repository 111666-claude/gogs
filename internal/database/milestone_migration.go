package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"github.com/cockroachdb/errors"
	"gorm.io/gorm"
)

// MilestoneMigrationIssue is one issue the migration preview lists as moving
// from the old milestone to the successor.
type MilestoneMigrationIssue struct {
	ID       int64  `json:"issueID"`
	Index    int64  `json:"index"`
	Title    string `json:"title"`
	IsPull   bool   `json:"isPull"`
	IsClosed bool   `json:"isClosed"`
}

// MilestoneMigrationPreview is the set of open issues a confirmed migration
// would move to the successor milestone, together with the opaque version the
// confirmation must echo.
type MilestoneMigrationPreview struct {
	RepoID              int64                      `json:"-"`
	OldMilestoneID      int64                      `json:"oldMilestoneID"`
	OldMilestoneName    string                     `json:"oldMilestoneName"`
	OldIsClosed         bool                       `json:"oldIsClosed"`
	TargetMilestoneID   int64                      `json:"targetMilestoneID"`
	TargetMilestoneName string                     `json:"targetMilestoneName"`
	TargetIsClosed      bool                       `json:"targetIsClosed"`
	Version             string                     `json:"version"`
	Issues              []*MilestoneMigrationIssue `json:"issues"`
	OpenIssueCount      int                        `json:"openIssueCount"`
	ClosedIssueCount    int                        `json:"closedIssueCount"`
}

// MilestoneMigrationResult is the outcome of a confirmed migration.
type MilestoneMigrationResult struct {
	OldMilestoneID    int64
	TargetMilestoneID int64
	MovedIssueIDs     []int64
	IssueIndexes      []int64
}

// ErrMilestoneMigrationInvalid reports a request that cannot be served, such as
// a missing version or a successor that is the milestone itself.
type ErrMilestoneMigrationInvalid struct {
	Reason string
}

func (err ErrMilestoneMigrationInvalid) Error() string {
	return err.Reason
}

// IsErrMilestoneMigrationInvalid reports whether the error is an invalid
// migration request.
func IsErrMilestoneMigrationInvalid(err error) bool {
	var target ErrMilestoneMigrationInvalid
	return errors.As(err, &target)
}

// ErrMilestoneMigrationConflict reports that the state behind the preview
// changed before confirmation, so nothing was migrated. The attached preview is
// the current plan the caller should show instead.
type ErrMilestoneMigrationConflict struct {
	Reason  string
	Preview *MilestoneMigrationPreview
}

func (err *ErrMilestoneMigrationConflict) Error() string {
	if err.Reason != "" {
		return err.Reason
	}
	return "milestone migration preview is no longer current"
}

// IsErrMilestoneMigrationConflict reports whether the error is a migration
// conflict.
func IsErrMilestoneMigrationConflict(err error) bool {
	var target *ErrMilestoneMigrationConflict
	return errors.As(err, &target)
}

// milestoneMigrationVersionPrefix marks the optimistic-concurrency token of a
// migration preview.
const milestoneMigrationVersionPrefix = "mp1-"

// milestoneMigrationVersionSnapshot is the state the preview version binds.
// The ordered issue IDs are the exact set of open issues of the old milestone
// at preview time.
type milestoneMigrationVersionSnapshot struct {
	Schema            int     `json:"schema"`
	RepoID            int64   `json:"repoID"`
	OldMilestoneID    int64   `json:"oldMilestoneID"`
	TargetMilestoneID int64   `json:"targetMilestoneID"`
	OldClosed         bool    `json:"oldClosed"`
	TargetClosed      bool    `json:"targetClosed"`
	IssueIDs          []int64 `json:"issueIDs"`
}

func milestoneMigrationVersion(snap milestoneMigrationVersionSnapshot) string {
	snap.Schema = 1
	// Struct fields and the ordered slice make the encoding deterministic.
	b, _ := json.Marshal(snap)
	sum := sha256.Sum256(b)
	return milestoneMigrationVersionPrefix + hex.EncodeToString(sum[:16])
}

func migrationVersionSnapshot(repoID int64, old, target *Milestone, issues []*Issue) milestoneMigrationVersionSnapshot {
	ids := make([]int64, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return milestoneMigrationVersionSnapshot{
		RepoID:            repoID,
		OldMilestoneID:    old.ID,
		TargetMilestoneID: target.ID,
		OldClosed:         old.IsClosed,
		TargetClosed:      target.IsClosed,
		IssueIDs:          ids,
	}
}

// listMigrationIssues returns the issues of the repository and milestone that
// are ordinary issues (not pull requests) in the given state, ordered by ID.
// The milestone page counts ordinary issues, so the migration scope matches
// the set the page shows.
func (s *MilestonesStore) listMigrationIssues(ctx context.Context, db *gorm.DB, repoID, milestoneID int64, isClosed bool) ([]*Issue, error) {
	issues := make([]*Issue, 0)
	err := db.WithContext(ctx).
		Where("repo_id = ? AND milestone_id = ? AND is_pull = ? AND is_closed = ?", repoID, milestoneID, false, isClosed).
		Order("id ASC").
		Find(&issues).Error
	return issues, errors.Wrap(err, "list migration issues")
}

func (s *MilestonesStore) countMigrationIssues(ctx context.Context, db *gorm.DB, repoID, milestoneID int64, isClosed bool) (int64, error) {
	var count int64
	err := db.WithContext(ctx).Model(new(Issue)).
		Where("repo_id = ? AND milestone_id = ? AND is_pull = ? AND is_closed = ?", repoID, milestoneID, false, isClosed).
		Count(&count).Error
	return count, errors.Wrap(err, "count migration issues")
}

// buildMigrationPreview assembles the preview for the given loaded milestones
// from the current database state on db, which may be a transaction.
func (s *MilestonesStore) buildMigrationPreview(ctx context.Context, db *gorm.DB, old, target *Milestone) (*MilestoneMigrationPreview, error) {
	openIssues, err := s.listMigrationIssues(ctx, db, old.RepoID, old.ID, false)
	if err != nil {
		return nil, err
	}
	closedCount, err := s.countMigrationIssues(ctx, db, old.RepoID, old.ID, true)
	if err != nil {
		return nil, err
	}

	items := make([]*MilestoneMigrationIssue, 0, len(openIssues))
	for _, issue := range openIssues {
		items = append(items, &MilestoneMigrationIssue{
			ID:       issue.ID,
			Index:    issue.Index,
			Title:    issue.Title,
			IsPull:   issue.IsPull,
			IsClosed: issue.IsClosed,
		})
	}
	return &MilestoneMigrationPreview{
		RepoID:              old.RepoID,
		OldMilestoneID:      old.ID,
		OldMilestoneName:    old.Name,
		OldIsClosed:         old.IsClosed,
		TargetMilestoneID:   target.ID,
		TargetMilestoneName: target.Name,
		TargetIsClosed:      target.IsClosed,
		Version:             milestoneMigrationVersion(migrationVersionSnapshot(old.RepoID, old, target, openIssues)),
		Issues:              items,
		OpenIssueCount:      len(items),
		ClosedIssueCount:    int(closedCount),
	}, nil
}

// PreviewMigration returns the open issues that confirming the migration
// would move from the old milestone to the successor, plus the version token
// the confirmation must present. Both milestones must belong to the same
// repository.
func (s *MilestonesStore) PreviewMigration(ctx context.Context, repoID, oldMilestoneID, targetMilestoneID int64) (*MilestoneMigrationPreview, error) {
	if oldMilestoneID <= 0 || targetMilestoneID <= 0 {
		return nil, ErrMilestoneMigrationInvalid{Reason: "milestone IDs are required"}
	}
	if oldMilestoneID == targetMilestoneID {
		return nil, ErrMilestoneMigrationInvalid{Reason: "the successor milestone must differ from the milestone being closed"}
	}
	old, err := s.GetByID(ctx, repoID, oldMilestoneID)
	if err != nil {
		return nil, err
	}
	target, err := s.GetByID(ctx, repoID, targetMilestoneID)
	if err != nil {
		return nil, err
	}
	return s.buildMigrationPreview(ctx, s.db, old, target)
}

// lockMilestoneForMigration takes the milestone row lock with the same no-op
// update the rest of the milestone code uses, then reads the locked row.
func lockMilestoneForMigration(ctx context.Context, db *gorm.DB, repoID, id int64) (*Milestone, error) {
	if err := db.WithContext(ctx).Exec("UPDATE milestone SET id = id WHERE repo_id = ? AND id = ?", repoID, id).Error; err != nil {
		return nil, errors.Wrap(err, "lock milestone")
	}
	m := new(Milestone)
	err := db.WithContext(ctx).Where("repo_id = ? AND id = ?", repoID, id).First(m).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrMilestoneNotExist{args: map[string]any{"repoID": repoID, "milestoneID": id}}
		}
		return nil, errors.Wrap(err, "read locked milestone")
	}
	return m, nil
}

// lockIssueForMigration takes the issue row lock with the same no-op update
// AssignIssue uses, so a close or a milestone move that holds the issue lock
// serializes with this migration.
func lockIssueForMigration(ctx context.Context, db *gorm.DB, issueID int64) error {
	return errors.Wrap(db.WithContext(ctx).Exec("UPDATE issue SET milestone_id = milestone_id WHERE id = ?", issueID).Error, "lock issue")
}

// ConfirmMigration re-validates the preview inside one transaction and moves
// exactly the issues the preview version names while they are still open on
// the old milestone, then closes the old milestone. Any mismatch returns
// ErrMilestoneMigrationConflict and rolls the whole transaction back, so no
// issue is moved and the old milestone stays open.
func (s *MilestonesStore) ConfirmMigration(ctx context.Context, repoID, oldMilestoneID, targetMilestoneID int64, version string) (*MilestoneMigrationResult, error) {
	if oldMilestoneID <= 0 || targetMilestoneID <= 0 {
		return nil, ErrMilestoneMigrationInvalid{Reason: "milestone IDs are required"}
	}
	if oldMilestoneID == targetMilestoneID {
		return nil, ErrMilestoneMigrationInvalid{Reason: "the successor milestone must differ from the milestone being closed"}
	}
	if strings.TrimSpace(version) == "" {
		return nil, ErrMilestoneMigrationInvalid{Reason: "the migration preview version is required"}
	}

	var result *MilestoneMigrationResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		store := newMilestonesStore(tx)

		// Lock the candidate issues first, in ID order, matching the lock order
		// of AssignIssue and issue closure: issue rows before milestone rows.
		candidateIssues, err := store.listMigrationIssues(ctx, tx, repoID, oldMilestoneID, false)
		if err != nil {
			return err
		}
		move := make([]*Issue, 0, len(candidateIssues))
		for _, issue := range candidateIssues {
			if err = lockIssueForMigration(ctx, tx, issue.ID); err != nil {
				return err
			}
			var current struct {
				MilestoneID int64
				IsClosed    bool
			}
			if err = tx.WithContext(ctx).Table("issue").
				Select("milestone_id", "is_closed").
				Where("id = ?", issue.ID).
				Take(&current).Error; err != nil {
				return errors.Wrap(err, "read locked issue")
			}
			// The lock keeps a concurrent close or move from committing after
			// this read; keep only issues still open on the old milestone.
			if current.MilestoneID == oldMilestoneID && !current.IsClosed {
				move = append(move, issue)
			}
		}

		// Lock the two milestones in ID order so a migration the other way
		// cannot deadlock with this one.
		milestoneIDs := []int64{oldMilestoneID, targetMilestoneID}
		slices.Sort(milestoneIDs)
		locked := make(map[int64]*Milestone, 2)
		for _, id := range milestoneIDs {
			m, err := lockMilestoneForMigration(ctx, tx, repoID, id)
			if err != nil {
				return err
			}
			locked[id] = m
		}
		old := locked[oldMilestoneID]
		target := locked[targetMilestoneID]

		conflict := func(reason string) error {
			preview, previewErr := store.buildMigrationPreview(ctx, tx, old, target)
			if previewErr != nil {
				return errors.Wrap(previewErr, "build conflict preview")
			}
			return &ErrMilestoneMigrationConflict{Reason: reason, Preview: preview}
		}

		if old.IsClosed {
			return conflict("the old milestone is already closed")
		}
		if target.IsClosed {
			return conflict("the successor milestone is closed")
		}

		// Re-verify the preview version against the locked authoritative set.
		expectedVersion := milestoneMigrationVersion(migrationVersionSnapshot(repoID, old, target, move))
		if version != expectedVersion {
			return conflict("the migration preview changed after it was generated")
		}

		movedIDs := make([]int64, 0, len(move))
		indexes := make([]int64, 0, len(move))
		for _, issue := range move {
			result := tx.WithContext(ctx).Exec(
				"UPDATE issue SET milestone_id = ? WHERE id = ? AND repo_id = ? AND milestone_id = ? AND is_pull = ? AND is_closed = ?",
				targetMilestoneID, issue.ID, repoID, oldMilestoneID, false, false,
			)
			if result.Error != nil {
				return errors.Wrap(result.Error, "move issue to successor milestone")
			}
			if result.RowsAffected != 1 {
				return conflict("an issue changed while the migration was confirmed")
			}
			// Keep the per-issue milestone mirror of issue_user in sync, as
			// AssignIssue does. Labels, comments and assignees are untouched.
			if err = tx.WithContext(ctx).Exec("UPDATE issue_user SET milestone_id = ? WHERE issue_id = ?", targetMilestoneID, issue.ID).Error; err != nil {
				return errors.Wrap(err, "update issue user milestone")
			}
			movedIDs = append(movedIDs, issue.ID)
			indexes = append(indexes, issue.Index)
		}

		// Move the issue counts between the milestones with the same atomic
		// increments the single-issue path uses.
		if len(move) > 0 {
			if err = store.addToCounts(ctx, &Milestone{ID: oldMilestoneID, RepoID: repoID}, -len(move), 0); err != nil {
				return errors.Wrap(err, "adjust old milestone counts")
			}
			if err = store.addToCounts(ctx, target, len(move), 0); err != nil {
				return errors.Wrap(err, "adjust successor milestone counts")
			}
		}

		// Close the old milestone as the final write of the migration.
		old.IsClosed = true
		old.ClosedDate = tx.NowFunc()
		if err = store.update(ctx, old, "is_closed", "closed_date_unix"); err != nil {
			return errors.Wrap(err, "close old milestone")
		}
		if err = store.countInRepo(ctx, repoID); err != nil {
			return errors.Wrap(err, "count repository milestones")
		}

		result = &MilestoneMigrationResult{
			OldMilestoneID:    oldMilestoneID,
			TargetMilestoneID: targetMilestoneID,
			MovedIssueIDs:     movedIDs,
			IssueIndexes:      indexes,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
