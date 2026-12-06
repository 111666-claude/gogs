package v1

import (
	"net/http"

	"github.com/cockroachdb/errors"

	"gogs.io/gogs/internal/database"
)

// issueDependency is an issue related to the issue of the route. Relations are
// always within one repository.
type issueDependency struct {
	Index int64  `json:"index"`
	Title string `json:"title"`
	State string `json:"state"`
}

func toIssueDependency(i *database.Issue) issueDependency {
	return issueDependency{
		Index: i.Index,
		Title: i.Title,
		State: string(i.State()),
	}
}

type issueDependenciesResponse struct {
	// BlockedBy are the prerequisites the issue is blocked by.
	BlockedBy []issueDependency `json:"blocked_by"`
	// Blocks are the issues blocked by the issue.
	Blocks []issueDependency `json:"blocks"`
}

func listIssueBlockers(c *apiContext) {
	issue, err := database.Handle.Issues().GetByIndex(c.Request().Context(), c.Repo.Repository.ID, c.ParamInt64("index"))
	if err != nil {
		c.NotFoundOrError(err, "get issue by index")
		return
	}

	store := database.Handle.IssueDependencies()
	blockers, err := store.ListDirectBlockers(c.Request().Context(), issue.ID)
	if err != nil {
		c.Error(err, "list blocked-by issues")
		return
	}
	dependents, err := store.ListDependents(c.Request().Context(), issue.ID)
	if err != nil {
		c.Error(err, "list blocking issues")
		return
	}

	resp := issueDependenciesResponse{
		BlockedBy: make([]issueDependency, 0, len(blockers)),
		Blocks:    make([]issueDependency, 0, len(dependents)),
	}
	for _, b := range blockers {
		resp.BlockedBy = append(resp.BlockedBy, toIssueDependency(b))
	}
	for _, d := range dependents {
		resp.Blocks = append(resp.Blocks, toIssueDependency(d))
	}
	c.JSONSuccess(&resp)
}

type addIssueBlockerRequest struct {
	// BlockerIndex is the number of the prerequisite issue in the same
	// repository.
	BlockerIndex int64 `json:"blocker_index" binding:"Required"`
}

func addIssueBlocker(c *apiContext, form addIssueBlockerRequest) {
	issue, err := database.Handle.Issues().GetByIndex(c.Request().Context(), c.Repo.Repository.ID, c.ParamInt64("index"))
	if err != nil {
		c.NotFoundOrError(err, "get issue by index")
		return
	}

	blocker, err := database.Handle.Issues().GetByIndex(c.Request().Context(), c.Repo.Repository.ID, form.BlockerIndex)
	if err != nil {
		if database.IsErrIssueNotExist(err) {
			c.NotFound()
			return
		}
		c.Error(err, "get blocker issue")
		return
	}
	if blocker.IsPull {
		c.ErrorStatus(http.StatusBadRequest, errors.New("only issues can be linked as blocking issues"))
		return
	}

	if _, err = database.Handle.IssueDependencies().Add(c.Request().Context(), issue, blocker); err != nil {
		switch {
		case database.IsErrIssueDependencySelf(err):
			c.ErrorStatus(http.StatusBadRequest, err)
		case database.IsErrIssueDependencyCycle(err):
			c.ErrorStatus(http.StatusConflict, err)
		case database.IsErrIssueDependencyCrossRepo(err):
			c.NotFound()
		default:
			c.Error(err, "add issue dependency")
		}
		return
	}

	c.JSON(http.StatusCreated, toIssueDependency(blocker))
}

func deleteIssueBlocker(c *apiContext) {
	issue, err := database.Handle.Issues().GetByIndex(c.Request().Context(), c.Repo.Repository.ID, c.ParamInt64("index"))
	if err != nil {
		c.NotFoundOrError(err, "get issue by index")
		return
	}
	blocker, err := database.Handle.Issues().GetByIndex(c.Request().Context(), c.Repo.Repository.ID, c.ParamInt64("blocker_index"))
	if err != nil {
		if database.IsErrIssueNotExist(err) {
			c.NotFound()
			return
		}
		c.Error(err, "get blocker issue")
		return
	}

	if err = database.Handle.IssueDependencies().Delete(c.Request().Context(), issue.ID, blocker.ID); err != nil {
		c.Error(err, "delete issue dependency")
		return
	}
	c.NoContent()
}

// respondIssueStatusError maps the blocking gate to 409 Conflict and every
// other status change error to the generic 500 response.
func respondIssueStatusError(c *apiContext, err error, operation string) {
	if database.IsErrIssueBlocked(err) {
		c.ErrorStatus(http.StatusConflict, err)
		return
	}
	c.Error(err, operation)
}
