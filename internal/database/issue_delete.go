package database

import (
	"context"

	"github.com/cockroachdb/errors"
	"gorm.io/gorm"
	"unknwon.dev/x/logx"
)

// Delete removes the issue and the rows tied to it. Blocking relations that
// involve the issue on either side are removed as well, so no relation points
// at a missing issue.
func (s *IssuesStore) Delete(ctx context.Context, logger *logx.Logger, issue *Issue) error {
	// Stopping midway, e.g., when the client disconnects, would leave a
	// partial change behind.
	ctx = context.WithoutCancel(ctx)

	var attachments []*Attachment
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := newIssueDependenciesStore(tx).DeleteByIssue(ctx, issue.ID); err != nil {
			return err
		}
		if err := deleteByColumn(tx, "issue_id", issue.ID,
			"comment",
			"issue_label",
			"issue_user",
		); err != nil {
			return err
		}

		// Attachments of the issue and of its comments both carry issue_id.
		if err := tx.Model(new(Attachment)).Where("issue_id = ?", issue.ID).Find(&attachments).Error; err != nil {
			return errors.Wrap(err, "list attachments")
		}
		if err := deleteByColumn(tx, "issue_id", issue.ID, "attachment"); err != nil {
			return err
		}

		if err := tx.Where("id = ?", issue.ID).Delete(new(Issue)).Error; err != nil {
			return errors.Wrap(err, "delete issue")
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Remove the attachment files after their rows are gone. The database
	// cleanup is the part that must succeed; a leftover file is logged.
	if err = newAttachmentsStore(s.db).Delete(ctx, true, attachments...); err != nil {
		logger.Error("Failed to delete attachments of issue", "issueID", issue.ID, "error", err)
	}
	return nil
}
