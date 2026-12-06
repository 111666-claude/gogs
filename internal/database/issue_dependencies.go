package database

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/cockroachdb/errors"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gogs.io/gogs/internal/conf"
)

// IssueDependency is a "blocked by" relation between two issues of the same
// repository. IssueID is the issue that is blocked, and BlockerID is the
// prerequisite issue that must be closed before it. The directed edge reads
// blocker -> blocked, while the table stores the reverse adjacency
// issue -> blocker for the "blocked by" panel.
type IssueDependency struct {
	ID          int64 `gorm:"primaryKey"`
	RepoID      int64 `gorm:"index:IDX_issue_dependency_repo_id;not null"`
	IssueID     int64 `gorm:"uniqueIndex:UQE_issue_dependency_pair,priority:1;index:IDX_issue_dependency_issue_id;not null"`
	BlockerID   int64 `gorm:"uniqueIndex:UQE_issue_dependency_pair,priority:2;index:IDX_issue_dependency_blocker_id;not null"`
	CreatedUnix int64
}

// BeforeCreate implements the GORM create hook.
func (d *IssueDependency) BeforeCreate(tx *gorm.DB) error {
	if d.CreatedUnix == 0 {
		d.CreatedUnix = tx.NowFunc().Unix()
	}
	return nil
}

// ErrIssueDependencySelf is returned when an issue is related to itself.
type ErrIssueDependencySelf struct {
	IssueID int64
}

func IsErrIssueDependencySelf(err error) bool {
	var e ErrIssueDependencySelf
	return errors.As(err, &e)
}

func (ErrIssueDependencySelf) Error() string {
	return "an issue cannot be blocked by itself"
}

// ErrIssueDependencyCycle is returned when adding a relation would make the
// dependency graph contain a cycle.
type ErrIssueDependencyCycle struct {
	// IssueID is the blocked issue of the new relation.
	IssueID int64
	// BlockerID is its blocker of the new relation.
	BlockerID int64
}

func IsErrIssueDependencyCycle(err error) bool {
	var e ErrIssueDependencyCycle
	return errors.As(err, &e)
}

func (e ErrIssueDependencyCycle) Error() string {
	return fmt.Sprintf("adding the relation from issue %d to issue %d would create a blocking cycle", e.IssueID, e.BlockerID)
}

// ErrIssueDependencyCrossRepo is returned when a relation tries to link issues
// of different repositories. Relations are strictly same-repository, and the
// HTTP layer resolves both sides inside one repository so this is a defensive
// guard rather than a reachable request error.
type ErrIssueDependencyCrossRepo struct {
	IssueID   int64
	BlockerID int64
}

func IsErrIssueDependencyCrossRepo(err error) bool {
	var e ErrIssueDependencyCrossRepo
	return errors.As(err, &e)
}

func (e ErrIssueDependencyCrossRepo) Error() string {
	return fmt.Sprintf("issues %d and %d must belong to the same repository", e.IssueID, e.BlockerID)
}

// ErrIssueBlocked is returned when closing an issue while at least one of its
// transitive prerequisite issues is still open. Blockers holds the open
// prerequisite issues, ordered by ID.
type ErrIssueBlocked struct {
	IssueIndex int64
	Blockers   []*Issue
}

func IsErrIssueBlocked(err error) bool {
	var e ErrIssueBlocked
	return errors.As(err, &e)
}

func (e ErrIssueBlocked) Error() string {
	indexes := make([]string, 0, len(e.Blockers))
	for _, b := range e.Blockers {
		indexes = append(indexes, fmt.Sprintf("#%d", b.Index))
	}
	return fmt.Sprintf("issue #%d cannot be closed because its blocking issues are still open: %s", e.IssueIndex, strings.Join(indexes, ", "))
}

// IssueDependenciesStore is the storage layer for "blocked by" relations.
type IssueDependenciesStore struct {
	db *gorm.DB
}

func newIssueDependenciesStore(db *gorm.DB) *IssueDependenciesStore {
	return &IssueDependenciesStore{db: db}
}

// Add creates the relation that issue is blocked by blocker. It rejects a
// self-reference, a cross-repository pair and a relation that would form a
// cycle. Adding an existing identical relation returns the existing row.
func (s *IssueDependenciesStore) Add(ctx context.Context, issue, blocker *Issue) (*IssueDependency, error) {
	if issue.ID == blocker.ID {
		return nil, ErrIssueDependencySelf{IssueID: issue.ID}
	}
	if issue.RepoID != blocker.RepoID {
		return nil, ErrIssueDependencyCrossRepo{IssueID: issue.ID, BlockerID: blocker.ID}
	}

	var dependency *IssueDependency
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Lock the repository row until commit, the same counter lock issue
		// creation uses, so concurrent additions in the repository run the
		// cycle check one at a time and cannot jointly close a cycle.
		if err := tx.Exec("UPDATE repository SET num_issues = num_issues WHERE id = ?", issue.RepoID).Error; err != nil {
			return errors.Wrap(err, "lock repository")
		}

		var existing IssueDependency
		err := tx.Where("issue_id = ? AND blocker_id = ?", issue.ID, blocker.ID).First(&existing).Error
		if err == nil {
			dependency = &existing
			return nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return errors.Wrap(err, "get issue dependency")
		}

		cycle, err := wouldCreateCycle(ctx, tx, issue.ID, blocker.ID)
		if err != nil {
			return err
		}
		if cycle {
			return ErrIssueDependencyCycle{IssueID: issue.ID, BlockerID: blocker.ID}
		}

		d := &IssueDependency{RepoID: issue.RepoID, IssueID: issue.ID, BlockerID: blocker.ID}
		if err := tx.Create(d).Error; err != nil {
			if isUniqueViolation(err) {
				if err := tx.Where("issue_id = ? AND blocker_id = ?", issue.ID, blocker.ID).First(&existing).Error; err != nil {
					return errors.Wrap(err, "get existing issue dependency")
				}
				dependency = &existing
				return nil
			}
			return errors.Wrap(err, "create issue dependency")
		}
		dependency = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	return dependency, nil
}

// wouldCreateCycle reports whether adding the edge issueID -> blockerID in
// the blocked-by adjacency (each issue points to the issues that block it)
// would create a cycle. A cycle exists when blockerID can already reach
// issueID by following blocker edges.
func wouldCreateCycle(ctx context.Context, db *gorm.DB, issueID, blockerID int64) (bool, error) {
	visited := make(map[int64]struct{})
	queue := []int64{blockerID}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if current == issueID {
			return true, nil
		}
		if _, ok := visited[current]; ok {
			continue
		}
		visited[current] = struct{}{}

		var next []int64
		if err := db.WithContext(ctx).Model(new(IssueDependency)).
			Where("issue_id = ?", current).
			Pluck("blocker_id", &next).Error; err != nil {
			return false, errors.Wrap(err, "list blocker relations")
		}
		queue = append(queue, next...)
	}
	return false, nil
}

// blockerClosureIDs returns the IDs of every transitive blocker of the issue
// with given ID, i.e., its direct blockers and their blockers.
func (s *IssueDependenciesStore) blockerClosureIDs(ctx context.Context, issueID int64) ([]int64, error) {
	seen := make(map[int64]struct{})
	queue := []int64{issueID}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		var blockerIDs []int64
		if err := s.db.WithContext(ctx).Model(new(IssueDependency)).
			Where("issue_id = ?", current).
			Pluck("blocker_id", &blockerIDs).Error; err != nil {
			return nil, errors.Wrap(err, "list blocker relations")
		}
		for _, id := range blockerIDs {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			queue = append(queue, id)
		}
	}
	return slices.Collect(maps.Keys(seen)), nil
}

// OpenBlockersForClose returns the open issues in the transitive blocker
// closure of the issue. Blocker rows are locked in ascending ID order when the
// database supports row locks, so a concurrent close of a prerequisite either
// commits first and is observed as closed, or waits for this check. The method
// must run inside the transaction that closes the issue.
func (s *IssueDependenciesStore) OpenBlockersForClose(ctx context.Context, issue *Issue) ([]*Issue, error) {
	closure, err := s.blockerClosureIDs(ctx, issue.ID)
	if err != nil {
		return nil, err
	}
	if len(closure) == 0 {
		return nil, nil
	}

	query := s.db.WithContext(ctx).Model(new(Issue)).Where("id IN ?", closure).Order("id ASC")
	if !conf.UseSQLite3 {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var blockers []*Issue
	if err := query.Find(&blockers).Error; err != nil {
		return nil, errors.Wrap(err, "lock blocker issues")
	}
	// Keep only the prerequisites that are still open.
	return slices.DeleteFunc(blockers, func(b *Issue) bool { return b.IsClosed }), nil
}

// OpenBlockers returns the open issues in the transitive blocker closure of
// the issue, without locking rows. It powers the blocking warning on issue
// pages and lists.
func (s *IssueDependenciesStore) OpenBlockers(ctx context.Context, issueID int64) ([]*Issue, error) {
	closure, err := s.blockerClosureIDs(ctx, issueID)
	if err != nil {
		return nil, err
	}
	if len(closure) == 0 {
		return nil, nil
	}
	var blockers []*Issue
	err = s.db.WithContext(ctx).
		Where("id IN ? AND is_closed = ?", closure, false).
		Order("id ASC").
		Find(&blockers).Error
	if err != nil {
		return nil, errors.Wrap(err, "list open blockers")
	}
	return blockers, nil
}

// ListDirectBlockers returns the direct blocker issues of the issue with given
// ID, in repository number order.
func (s *IssueDependenciesStore) ListDirectBlockers(ctx context.Context, issueID int64) ([]*Issue, error) {
	indexCol := s.db.Statement.Quote("index")
	var issues []*Issue
	err := s.db.WithContext(ctx).
		Joins("JOIN issue_dependency AS d ON d.blocker_id = issue.id").
		Where("d.issue_id = ?", issueID).
		Order("issue." + indexCol + " ASC, issue.id ASC").
		Find(&issues).Error
	if err != nil {
		return nil, errors.Wrap(err, "list direct blockers")
	}
	return issues, nil
}

// ListDependents returns the issues directly blocked by the issue with given
// ID, in repository number order.
func (s *IssueDependenciesStore) ListDependents(ctx context.Context, blockerID int64) ([]*Issue, error) {
	indexCol := s.db.Statement.Quote("index")
	var issues []*Issue
	err := s.db.WithContext(ctx).
		Joins("JOIN issue_dependency AS d ON d.issue_id = issue.id").
		Where("d.blocker_id = ?", blockerID).
		Order("issue." + indexCol + " ASC, issue.id ASC").
		Find(&issues).Error
	if err != nil {
		return nil, errors.Wrap(err, "list dependent issues")
	}
	return issues, nil
}

// ListDirectBlockersForIssues returns the direct blocker issues of each given
// issue ID, keyed by the blocked issue ID. It loads only the columns the list
// views need.
func (s *IssueDependenciesStore) ListDirectBlockersForIssues(ctx context.Context, issueIDs []int64) (map[int64][]*Issue, error) {
	result := make(map[int64][]*Issue, len(issueIDs))
	if len(issueIDs) == 0 {
		return result, nil
	}

	var relations []*IssueDependency
	if err := s.db.WithContext(ctx).
		Where("issue_id IN ?", issueIDs).
		Order("id ASC").
		Find(&relations).Error; err != nil {
		return nil, errors.Wrap(err, "list issue dependencies")
	}
	if len(relations) == 0 {
		return result, nil
	}

	blockerIDs := make([]int64, 0, len(relations))
	for _, rel := range relations {
		blockerIDs = append(blockerIDs, rel.BlockerID)
	}
	var blockers []*Issue
	if err := s.db.WithContext(ctx).Where("id IN ?", blockerIDs).Find(&blockers).Error; err != nil {
		return nil, errors.Wrap(err, "list blocker issues")
	}
	byID := make(map[int64]*Issue, len(blockers))
	for _, b := range blockers {
		byID[b.ID] = b
	}
	for _, rel := range relations {
		if b := byID[rel.BlockerID]; b != nil {
			result[rel.IssueID] = append(result[rel.IssueID], b)
		}
	}
	return result, nil
}

// Delete removes the relation between the given pair. Deleting a missing
// relation is not an error.
func (s *IssueDependenciesStore) Delete(ctx context.Context, issueID, blockerID int64) error {
	err := s.db.WithContext(ctx).
		Where("issue_id = ? AND blocker_id = ?", issueID, blockerID).
		Delete(new(IssueDependency)).Error
	if err != nil {
		return errors.Wrap(err, "delete issue dependency")
	}
	return nil
}

// DeleteByIssue removes every relation the issue takes part in, on either side.
// It is called when an issue is deleted.
func (s *IssueDependenciesStore) DeleteByIssue(ctx context.Context, issueID int64) error {
	err := s.db.WithContext(ctx).
		Where("issue_id = ? OR blocker_id = ?", issueID, issueID).
		Delete(new(IssueDependency)).Error
	if err != nil {
		return errors.Wrap(err, "delete issue dependencies of issue")
	}
	return nil
}
