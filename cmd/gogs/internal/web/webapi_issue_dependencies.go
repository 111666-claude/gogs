package web

import (
	"context"
	"net/http"
	"strconv"

	"github.com/cockroachdb/errors"
	"github.com/flamego/flamego"
	"unknwon.dev/x/logx"

	"gogs.io/gogs/internal/database"
	"gogs.io/gogs/internal/i18n"
)

// issueDependencyView describes an issue related to the issue of the route.
// Relations are always between issues of the same repository, so the index is
// enough to build the link.
type issueDependencyView struct {
	Index    int64  `json:"index"`
	Title    string `json:"title"`
	IsClosed bool   `json:"isClosed"`
}

func toIssueDependencyViews(issues []*database.Issue) []issueDependencyView {
	views := make([]issueDependencyView, 0, len(issues))
	for _, issue := range issues {
		views = append(views, issueDependencyView{
			Index:    issue.Index,
			Title:    issue.Title,
			IsClosed: issue.IsClosed,
		})
	}
	return views
}

// issueDependencySummary is the blocking relations of an issue and the warning
// state derived from them.
type issueDependencySummary struct {
	// BlockedBy are the direct prerequisites of the issue.
	BlockedBy []issueDependencyView `json:"blockedBy"`
	// Blocks are the issues directly blocked by the issue.
	Blocks []issueDependencyView `json:"blocks"`
	// OpenPrerequisites are the open issues in the transitive blocker closure,
	// i.e., what still prevents the issue from being closed or why a closed
	// issue shows a warning after a prerequisite reopened.
	OpenPrerequisites []issueDependencyView `json:"openPrerequisites"`
	// BlockingWarning is true when the issue is closed but one of its
	// transitive prerequisites is open again. The closed state is kept as
	// history; the warning only signals the reopened blocker.
	BlockingWarning bool `json:"blockingWarning"`
	// Blocked is true when the issue is open and one of its transitive
	// prerequisites is still open, so closing it is rejected.
	Blocked bool `json:"blocked"`
}

// loadIssueDependencySummary loads both relation directions and computes the
// blocking state from the transitive blocker closure.
func loadIssueDependencySummary(ctx context.Context, issue *database.Issue) (*issueDependencySummary, error) {
	store := database.Handle.IssueDependencies()

	blockers, err := store.ListDirectBlockers(ctx, issue.ID)
	if err != nil {
		return nil, errors.Wrap(err, "list blocked-by relations")
	}
	dependents, err := store.ListDependents(ctx, issue.ID)
	if err != nil {
		return nil, errors.Wrap(err, "list blocking relations")
	}
	openPrerequisites, err := store.OpenBlockers(ctx, issue.ID)
	if err != nil {
		return nil, errors.Wrap(err, "list open prerequisites")
	}

	summary := &issueDependencySummary{
		BlockedBy:         toIssueDependencyViews(blockers),
		Blocks:            toIssueDependencyViews(dependents),
		OpenPrerequisites: toIssueDependencyViews(openPrerequisites),
	}
	if len(openPrerequisites) > 0 {
		if issue.IsClosed {
			summary.BlockingWarning = true
		} else {
			summary.Blocked = true
		}
	}
	return summary, nil
}

// getRepoIssueBlockers returns the relations of the issue of the route.
func getRepoIssueBlockers(c flamego.Context, logger *logx.Logger, repoCtx *repoContext, issue *database.Issue) (statusCode int, resp *issueDependencySummary, err error) {
	resp, err = loadIssueDependencySummary(c.Request().Context(), issue)
	if err != nil {
		logger.Error("Failed to list issue dependencies", "issueID", issue.ID, "repoID", repoCtx.Repo.ID, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "list issue dependencies")
	}
	return http.StatusOK, resp, nil
}

type repoIssueBlockerRequest struct {
	// BlockerIndex is the number of the prerequisite issue in the same
	// repository that the route issue is blocked by.
	BlockerIndex int64 `json:"blockerIndex"`
}

// postRepoIssueBlocker adds a "blocked by" relation from the route issue to
// the issue with the given index of the same repository.
func postRepoIssueBlocker(c flamego.Context, logger *logx.Logger, l i18n.Locale, repoCtx *repoContext, issue *database.Issue, req repoIssueBlockerRequest) (statusCode int, resp any, err error) {
	ctx := c.Request().Context()
	if req.BlockerIndex <= 0 {
		return http.StatusBadRequest, &bindingErrorResponse{Error: l.Tr("repo::issues.blocker_index_required")}, nil
	}

	// Resolve inside the route repository only. A cross-repository reference
	// has no match here and answers the same generic 404 as a missing issue,
	// so the existence of private issues of other repositories never leaks.
	blocker, err := database.Handle.Issues().GetByIndex(ctx, repoCtx.Repo.ID, req.BlockerIndex)
	if err != nil {
		if database.IsErrIssueNotExist(err) {
			return http.StatusNotFound, nil, errors.New("issue does not exist")
		}
		logger.Error("Failed to get blocker issue", "blockerIndex", req.BlockerIndex, "repoID", repoCtx.Repo.ID, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "get blocker issue")
	}
	if blocker.IsPull {
		return http.StatusBadRequest, &bindingErrorResponse{Error: l.Tr("repo::issues.blocker_only_issues")}, nil
	}

	if _, err = database.Handle.IssueDependencies().Add(ctx, issue, blocker); err != nil {
		switch {
		case database.IsErrIssueDependencySelf(err):
			return http.StatusBadRequest, &bindingErrorResponse{Error: l.Tr("repo::issues.blocker_self")}, nil
		case database.IsErrIssueDependencyCycle(err):
			return http.StatusConflict, &bindingErrorResponse{Error: l.Tr("repo::issues.blocker_cycle")}, nil
		case database.IsErrIssueDependencyCrossRepo(err):
			return http.StatusNotFound, nil, errors.New("issue does not exist")
		}
		logger.Error("Failed to add issue dependency", "issueID", issue.ID, "blockerID", blocker.ID, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "add issue dependency")
	}

	return http.StatusCreated, issueDependencyView{
		Index:    blocker.Index,
		Title:    blocker.Title,
		IsClosed: blocker.IsClosed,
	}, nil
}

// deleteRepoIssueBlocker removes the relation to the blocker issue with the
// index in the route.
func deleteRepoIssueBlocker(c flamego.Context, logger *logx.Logger, repoCtx *repoContext, issue *database.Issue) (statusCode int, resp any, err error) {
	ctx := c.Request().Context()
	blockerIndex, _ := strconv.ParseInt(c.Param("blockerIndex"), 10, 64)
	if blockerIndex <= 0 {
		return http.StatusNotFound, nil, errors.New("issue does not exist")
	}

	blocker, err := database.Handle.Issues().GetByIndex(ctx, repoCtx.Repo.ID, blockerIndex)
	if err != nil {
		if database.IsErrIssueNotExist(err) {
			return http.StatusNotFound, nil, errors.New("issue does not exist")
		}
		logger.Error("Failed to get blocker issue", "blockerIndex", blockerIndex, "repoID", repoCtx.Repo.ID, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "get blocker issue")
	}

	if err = database.Handle.IssueDependencies().Delete(ctx, issue.ID, blocker.ID); err != nil {
		logger.Error("Failed to delete issue dependency", "issueID", issue.ID, "blockerID", blocker.ID, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "delete issue dependency")
	}
	return http.StatusNoContent, nil, nil
}

// repoIssueBlockedResponse is the 409 body when closing an issue is rejected
// because prerequisites are still open.
type repoIssueBlockedResponse struct {
	Error    string                `json:"error"`
	Blockers []issueDependencyView `json:"blockers"`
}

// deleteRepoIssue deletes the issue and its relations. Only repository
// administrators can delete an issue.
func deleteRepoIssue(c flamego.Context, logger *logx.Logger, repoCtx *repoContext, issue *database.Issue) (statusCode int, resp any, err error) {
	if !repoCtx.Viewer.CanAdminister() {
		return http.StatusForbidden, nil, errors.New("only repository administrators can delete an issue")
	}
	if err = database.Handle.Issues().Delete(c.Request().Context(), logger, issue); err != nil {
		logger.Error("Failed to delete issue", "issueID", issue.ID, "repoID", repoCtx.Repo.ID, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "delete issue")
	}
	return http.StatusNoContent, nil, nil
}
