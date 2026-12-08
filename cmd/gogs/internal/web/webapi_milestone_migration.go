package web

import (
	"context"
	"net/http"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/flamego/flamego"
	"unknwon.dev/x/logx"

	"gogs.io/gogs/internal/api/v1types"
	"gogs.io/gogs/internal/database"
)

type repoMilestoneMigrationRef struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	IsClosed bool   `json:"isClosed"`
}

type repoMilestoneMigrationIssue struct {
	IssueID int64  `json:"issueID"`
	Index   int64  `json:"index"`
	Title   string `json:"title"`
}

type repoMilestoneMigrationPreviewResponse struct {
	OldMilestone     repoMilestoneMigrationRef     `json:"oldMilestone"`
	TargetMilestone  repoMilestoneMigrationRef     `json:"targetMilestone"`
	Version          string                        `json:"version"`
	Items            []repoMilestoneMigrationIssue `json:"items"`
	OpenIssueCount   int                           `json:"openIssueCount"`
	ClosedIssueCount int                           `json:"closedIssueCount"`
}

type repoMilestoneMigrateRequest struct {
	// TargetMilestoneID is the successor milestone of the same repository.
	TargetMilestoneID int64 `json:"targetMilestoneID"`
	// Version is the preview version the confirmation was made from.
	Version string `json:"version"`
}

type repoMilestoneMigrationResultResponse struct {
	OldMilestoneID    int64   `json:"oldMilestoneID"`
	TargetMilestoneID int64   `json:"targetMilestoneID"`
	MovedCount        int     `json:"movedCount"`
	IssueIndexes      []int64 `json:"issueIndexes"`
}

type repoMilestoneMigrationConflictResponse struct {
	Error   string                                 `json:"error"`
	Reason  string                                 `json:"reason"`
	Preview *repoMilestoneMigrationPreviewResponse `json:"preview,omitempty"`
}

func toRepoMilestoneMigrationPreview(p *database.MilestoneMigrationPreview) *repoMilestoneMigrationPreviewResponse {
	items := make([]repoMilestoneMigrationIssue, 0, len(p.Issues))
	for _, issue := range p.Issues {
		items = append(items, repoMilestoneMigrationIssue{
			IssueID: issue.ID,
			Index:   issue.Index,
			Title:   issue.Title,
		})
	}
	return &repoMilestoneMigrationPreviewResponse{
		OldMilestone: repoMilestoneMigrationRef{
			ID:       p.OldMilestoneID,
			Name:     p.OldMilestoneName,
			IsClosed: p.OldIsClosed,
		},
		TargetMilestone: repoMilestoneMigrationRef{
			ID:       p.TargetMilestoneID,
			Name:     p.TargetMilestoneName,
			IsClosed: p.TargetIsClosed,
		},
		Version:          p.Version,
		Items:            items,
		OpenIssueCount:   p.OpenIssueCount,
		ClosedIssueCount: p.ClosedIssueCount,
	}
}

// getRepoMilestoneMigrationPreview returns the open issues that confirming the
// migration would move from the route milestone to the milestone named by
// targetMilestoneID, with the version the confirmation must echo.
func getRepoMilestoneMigrationPreview(c flamego.Context, logger *logx.Logger, repoCtx *repoContext, old *database.Milestone) (statusCode int, resp any, err error) {
	ctx := c.Request().Context()
	targetID := c.QueryInt64("targetMilestoneID")
	if targetID <= 0 {
		msg := "Choose the successor milestone."
		return http.StatusBadRequest, &bindingErrorResponse{Fields: fieldErrors{"targetMilestoneID": &msg}}, nil
	}
	if _, err = database.Handle.Milestones().GetByID(ctx, repoCtx.Repo.ID, targetID); err != nil {
		if database.IsErrMilestoneNotExist(err) {
			return http.StatusBadRequest, nil, errors.New("successor milestone does not exist")
		}
		logger.Error("Failed to get successor milestone", "repoID", repoCtx.Repo.ID, "targetMilestoneID", targetID, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "get successor milestone")
	}

	preview, err := database.Handle.Milestones().PreviewMigration(ctx, repoCtx.Repo.ID, old.ID, targetID)
	if err != nil {
		if database.IsErrMilestoneMigrationInvalid(err) || database.IsErrMilestoneNotExist(err) {
			return http.StatusBadRequest, nil, err
		}
		logger.Error("Failed to preview milestone migration", "repoID", repoCtx.Repo.ID, "oldMilestoneID", old.ID, "targetMilestoneID", targetID, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "preview milestone migration")
	}
	return http.StatusOK, toRepoMilestoneMigrationPreview(preview), nil
}

// postRepoMilestoneMigrate confirms the preview: the store re-validates the
// issue set, the successor and the preview version in one transaction and
// moves the issues or rolls back entirely. Webhooks are prepared only after
// the commit on the successful path, so a repeated confirmation that hits a
// conflict sends no second round.
func postRepoMilestoneMigrate(c flamego.Context, logger *logx.Logger, viewer *database.User, repoCtx *repoContext, old *database.Milestone, req repoMilestoneMigrateRequest) (statusCode int, resp any, err error) {
	ctx := c.Request().Context()
	if req.TargetMilestoneID <= 0 {
		msg := "Choose the successor milestone."
		return http.StatusBadRequest, &bindingErrorResponse{Fields: fieldErrors{"targetMilestoneID": &msg}}, nil
	}
	if strings.TrimSpace(req.Version) == "" {
		msg := "The migration preview version is missing. Open the preview again and confirm it."
		return http.StatusBadRequest, &bindingErrorResponse{Fields: fieldErrors{"version": &msg}}, nil
	}

	result, err := database.Handle.Milestones().ConfirmMigration(ctx, repoCtx.Repo.ID, old.ID, req.TargetMilestoneID, req.Version)
	if err != nil {
		var conflict *database.ErrMilestoneMigrationConflict
		if errors.As(err, &conflict) {
			return http.StatusConflict, &repoMilestoneMigrationConflictResponse{
				Error:   conflict.Error(),
				Reason:  "preview_changed",
				Preview: toRepoMilestoneMigrationPreview(conflict.Preview),
			}, nil
		}
		if database.IsErrMilestoneMigrationInvalid(err) {
			return http.StatusBadRequest, nil, err
		}
		if database.IsErrMilestoneNotExist(err) {
			return http.StatusNotFound, nil, errors.New("milestone does not exist")
		}
		logger.Error("Failed to migrate milestone issues", "repoID", repoCtx.Repo.ID, "oldMilestoneID", old.ID, "targetMilestoneID", req.TargetMilestoneID, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "migrate milestone")
	}

	prepareMilestoneMigrationWebhooks(ctx, logger, repoCtx, viewer, result)

	return http.StatusOK, &repoMilestoneMigrationResultResponse{
		OldMilestoneID:    result.OldMilestoneID,
		TargetMilestoneID: result.TargetMilestoneID,
		MovedCount:        len(result.MovedIssueIDs),
		IssueIndexes:      result.IssueIndexes,
	}, nil
}

// prepareMilestoneMigrationWebhooks emits one milestoned issue event per moved
// issue, matching what changing a single issue milestone emits. Preparation
// failures are logged but do not undo the committed migration.
func prepareMilestoneMigrationWebhooks(ctx context.Context, logger *logx.Logger, repoCtx *repoContext, viewer *database.User, result *database.MilestoneMigrationResult) {
	webhooks := database.Handle.Webhooks()
	repo := repoCtx.Repo
	repo.Owner = repoCtx.Owner
	for i, issueID := range result.MovedIssueIDs {
		issue, err := database.Handle.Issues().GetByID(ctx, issueID)
		if err != nil {
			logger.Error("Failed to load migrated issue for webhook", "issueID", issueID, "error", err)
			continue
		}
		issue.Repo = repo
		index := result.IssueIndexes[i]
		err = webhooks.Prepare(ctx, logger, repo, database.HookEventTypeIssues, &v1types.WebhookIssuesPayload{
			Action:     v1types.WebhookIssueMilestoned,
			Index:      index,
			Issue:      issue.APIFormat(),
			Repository: repo.APIFormatLegacy(logger, nil),
			Sender:     viewer.APIFormat(),
		})
		if err != nil {
			logger.Error("Failed to prepare milestone migration webhook", "issueID", issueID, "index", index, "error", err)
		}
	}
}
