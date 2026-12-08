package database

import (
	"context"
	"maps"
	"slices"

	"github.com/cockroachdb/errors"
	"gorm.io/gorm"
	"unknwon.dev/x/logx"
)

// Confidential issues are security reports that must not reveal their title or
// even their existence to visitors who cannot handle them. Their audience is
// exactly their poster and the users with write access or higher to the
// repository. Access is recomputed on every request from the access table, so
// revoking a collaborator or transferring a repository takes effect immediately.

// CanViewConfidential reports whether a viewer with the given repository write
// access may read the issue. Callers have already enforced repository-level
// read access.
func (issue *Issue) CanViewConfidential(viewerID int64, canWrite bool) bool {
	if !issue.IsConfidential {
		return true
	}
	return viewerID > 0 && (issue.PosterID == viewerID || canWrite)
}

// applyConfidentialVisibility restricts an issue query to the issues the
// viewer may see. The correlated subqueries evaluate the current repository
// membership, so no permission snapshot is cached on the issue. The alias is
// the qualifier of the issue table ("issue" for qualified queries, "" for
// single-table queries).
func applyConfidentialVisibility(db *gorm.DB, alias string, viewerID int64) *gorm.DB {
	col := func(name string) string {
		if alias == "" {
			return name
		}
		return alias + "." + name
	}
	if viewerID <= 0 {
		return db.Where(col("is_confidential")+" = ?", false)
	}
	// Quote the membership and repository tables for dialects where a name is
	// a keyword or needs escaping.
	accessTable := db.Statement.Quote("access")
	repositoryTable := db.Statement.Quote("repository")
	// A site administrator is handled by the caller through the write access
	// mode of the request context, which newViewer and repoAssignment set to
	// owner for admins. The SQL scope only needs the membership and ownership
	// checks below.
	return db.Where(
		"("+col("is_confidential")+" = ? OR "+col("poster_id")+" = ? OR "+
			"EXISTS (SELECT 1 FROM "+accessTable+" confidential_access WHERE confidential_access.repo_id = "+col("repo_id")+
			" AND confidential_access.user_id = ? AND confidential_access.mode >= ?) OR "+
			"EXISTS (SELECT 1 FROM "+repositoryTable+" confidential_repo WHERE confidential_repo.id = "+col("repo_id")+
			" AND confidential_repo.owner_id = ?))",
		false, viewerID, viewerID, AccessModeWrite, viewerID,
	)
}

// confidentialRecipientIDs returns the users who may receive notifications
// about a confidential issue: its poster and every user with write access or
// higher to its repository.
func (s *IssuesStore) confidentialRecipientIDs(ctx context.Context, repo *Repository, issue *Issue) (map[int64]struct{}, error) {
	allowed := map[int64]struct{}{issue.PosterID: {}}
	writers, err := newReposStore(s.db).ListWriters(ctx, repo)
	if err != nil {
		return nil, errors.Wrap(err, "list writers")
	}
	for _, writer := range writers {
		allowed[writer.ID] = struct{}{}
	}
	return allowed, nil
}

// notifyConfidentialWatchers creates the per-recipient activity rows of a
// confidential issue event only for the users allowed to see it. The action is
// marked private so it stays out of the public activity feeds of the actor's
// profile, while each recipient still sees it in their own dashboard feed.
func (s *IssuesStore) notifyConfidentialWatchers(ctx context.Context, act *Action, repo *Repository, issue *Issue) error {
	allowed, err := s.confidentialRecipientIDs(ctx, repo, issue)
	if err != nil {
		return err
	}

	watches, err := newReposStore(s.db).ListWatches(ctx, act.RepoID)
	if err != nil {
		return errors.Wrap(err, "list watches")
	}

	recipients := map[int64]struct{}{act.ActUserID: {}}
	for _, watch := range watches {
		if _, ok := allowed[watch.UserID]; ok {
			recipients[watch.UserID] = struct{}{}
		}
	}
	// The poster is always a recipient of the creation event as the actor, but
	// later events are emitted by maintainers and the poster may not watch the
	// repository.
	if issue.PosterID > 0 {
		recipients[issue.PosterID] = struct{}{}
	}

	act.IsPrivate = true
	actions := make([]*Action, 0, len(recipients))
	for userID := range maps.Keys(recipients) {
		tmp := *act
		tmp.UserID = userID
		actions = append(actions, &tmp)
	}
	slices.SortFunc(actions, func(a, b *Action) int { return int(a.UserID - b.UserID) })
	return s.db.WithContext(ctx).CreateInBatches(actions, 500).Error
}

// LiftConfidential makes a confidential issue ordinary and publishes exactly
// one announcement: one activity event fan-out and one round of participant
// mail. It is the only way to remove the confidential flag, and callers must
// have verified the maintainer confirmation.
func (s *IssuesStore) LiftConfidential(ctx context.Context, logger *logx.Logger, doer *User, repo *Repository, issue *Issue) error {
	ctx = context.WithoutCancel(ctx)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(new(Issue)).
			Where("id = ? AND is_confidential = ?", issue.ID, true).
			UpdateColumns(map[string]any{"is_confidential": false, "updated_unix": tx.NowFunc().Unix()})
		if result.Error != nil {
			return errors.Wrap(result.Error, "lift confidential flag")
		}
		if result.RowsAffected == 0 {
			// Already public; the announcement must not be published twice.
			return errConfidentialAlreadyLifted
		}
		issue.IsConfidential = false
		issue.UpdatedUnix = tx.NowFunc().Unix()

		comment, err := newCommentsStore(tx).create(ctx, logger, &CreateCommentOptions{
			Type:  CommentTypeConfidentiality,
			Doer:  doer,
			Repo:  repo,
			Issue: issue,
		})
		if err != nil {
			return errors.Wrap(err, "create confidentiality comment")
		}
		issue.Comments = append(issue.Comments, comment)
		return nil
	})
	if errors.Is(err, errConfidentialAlreadyLifted) {
		return nil
	}
	if err != nil {
		return err
	}
	return nil
}

// errConfidentialAlreadyLifted is returned internally when the issue is no
// longer confidential, e.g., because a concurrent lift won.
var errConfidentialAlreadyLifted = errors.New("issue is not confidential")
