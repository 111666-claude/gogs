package integrationtests

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gogs.io/gogs/internal/database"
)

type dependencyView struct {
	Index    int64  `json:"index"`
	Title    string `json:"title"`
	IsClosed bool   `json:"isClosed"`
}

type dependenciesView struct {
	BlockedBy []dependencyView `json:"blockedBy"`
	Blocks    []dependencyView `json:"blocks"`
}

type issueWithDependencies struct {
	issueView
	Dependencies *struct {
		BlockedBy       []dependencyView `json:"blockedBy"`
		Blocks          []dependencyView `json:"blocks"`
		BlockingWarning bool             `json:"blockingWarning"`
		Blocked         bool             `json:"blocked"`
	} `json:"dependencies"`
}

type issueListItemWithDependencies struct {
	Index           int64            `json:"index"`
	IsClosed        bool             `json:"isClosed"`
	Blockers        []dependencyView `json:"blockers"`
	BlockedByOpen   bool             `json:"blockedByOpen"`
	BlockingWarning bool             `json:"blockingWarning"`
}

type issueListWithDependencies struct {
	Items []issueListItemWithDependencies `json:"items"`
}

type blockedCloseResponse struct {
	Error    string           `json:"error"`
	Blockers []dependencyView `json:"blockers"`
}

func addIssueBlocker(t *testing.T, c *client, repo *Repository, issueIndex, blockerIndex int64) (int, []byte) {
	t.Helper()
	return c.do(http.MethodPost, issueAPIPath(repo, "issues", issueIndex, "blockers"),
		map[string]any{"blockerIndex": blockerIndex})
}

func getIssueDependencies(t *testing.T, c *client, repo *Repository, issueIndex int64) *dependenciesView {
	t.Helper()
	var v dependenciesView
	c.doJSON(http.MethodGet, issueAPIPath(repo, "issues", issueIndex, "blockers"), nil, http.StatusOK, &v)
	return &v
}

// TestIssueDependencies covers the "blocked by" relations of same-repository
// issues: the A -> B -> C chain, the rejected C -> A cycle and self
// references, the close gate with two users racing, the reopen warning on
// closed issues, visibility in lists, cross-repository private isolation, and
// cleanup when an issue or a relation is deleted.
func TestIssueDependencies(t *testing.T) {
	t.Parallel()

	owner := seedUser(t, CreateUserOptions{})
	writer := seedUser(t, CreateUserOptions{})
	stranger := seedUser(t, CreateUserOptions{})

	repo := seedRepository(t, owner.ID, CreateRepositoryOptions{})
	secretRepo := seedRepository(t, stranger.ID, CreateRepositoryOptions{Private: true})
	repoSettingsAddCollaborator(t, repo, writer, database.AccessModeWrite)

	ownerClient := authenticatedClient(t, owner)
	writerClient := authenticatedClient(t, writer)
	strangerClient := authenticatedClient(t, stranger)

	// The private repository of another team has an issue nobody in the
	// first team may reference or read.
	secretIndex := issueCreate(t, strangerClient, secretRepo, "Secret cross-team plan", "private details")
	require.Equal(t, int64(1), secretIndex)
	status, body := ownerClient.do(http.MethodGet, issueAPIPath(secretRepo, "issues", secretIndex), nil)
	require.Equal(t, http.StatusNotFound, status, "owner must not see the private issue: %s", body)
	status, body = writerClient.do(http.MethodGet, issueAPIPath(secretRepo, "issues", secretIndex), nil)
	require.Equal(t, http.StatusNotFound, status, "collaborator must not see the private issue: %s", body)

	// A -> B -> C, arrows meaning "blocks".
	a := issueCreate(t, ownerClient, repo, "A root prerequisite", "")
	b := issueCreate(t, ownerClient, repo, "B middle ticket", "")
	c := issueCreate(t, ownerClient, repo, "C follow-up ticket", "")
	require.Equal(t, []int64{1, 2, 3}, []int64{a, b, c})

	status, body = addIssueBlocker(t, ownerClient, repo, b, a)
	require.Equal(t, http.StatusCreated, status, "link B blocked by A: %s", body)
	status, body = addIssueBlocker(t, ownerClient, repo, c, b)
	require.Equal(t, http.StatusCreated, status, "link C blocked by B: %s", body)

	depsC := getIssueDependencies(t, ownerClient, repo, c)
	require.Len(t, depsC.BlockedBy, 1)
	assert.Equal(t, b, depsC.BlockedBy[0].Index)
	depsB := getIssueDependencies(t, ownerClient, repo, b)
	require.Len(t, depsB.BlockedBy, 1)
	assert.Equal(t, a, depsB.BlockedBy[0].Index)
	require.Len(t, depsB.Blocks, 1)
	assert.Equal(t, c, depsB.Blocks[0].Index)

	// The writer collaborator sees the same relations.
	writerDepsC := getIssueDependencies(t, writerClient, repo, c)
	assert.Equal(t, depsC.BlockedBy, writerDepsC.BlockedBy)

	// The C -> A edge would close the cycle A -> B -> C -> A.
	status, body = addIssueBlocker(t, ownerClient, repo, a, c)
	assert.Equal(t, http.StatusConflict, status, "cycle must be rejected: %s", body)
	var cycleErr map[string]string
	require.NoError(t, json.Unmarshal(body, &cycleErr))
	assert.Contains(t, cycleErr["error"], "cycle")
	depsA := getIssueDependencies(t, ownerClient, repo, a)
	assert.Empty(t, depsA.BlockedBy, "the rejected cycle created no relation")

	// Self reference is a 400.
	status, body = addIssueBlocker(t, ownerClient, repo, a, a)
	assert.Equal(t, http.StatusBadRequest, status, "self reference: %s", body)

	// An unknown index answers 404 and never echoes the private issue.
	status, body = addIssueBlocker(t, ownerClient, repo, c, 9999)
	assert.Equal(t, http.StatusNotFound, status, "unknown blocker: %s", body)
	assert.NotContains(t, string(body), "Secret cross-team plan")

	// The issue detail carries the derived blocked state.
	var cDetail issueWithDependencies
	ownerClient.doJSON(http.MethodGet, issueAPIPath(repo, "issues", c), nil, http.StatusOK, &cDetail)
	require.NotNil(t, cDetail.Dependencies)
	assert.True(t, cDetail.Dependencies.Blocked)
	assert.False(t, cDetail.Dependencies.BlockingWarning)

	// The open list carries the markers for both members.
	var openList issueListWithDependencies
	ownerClient.doJSON(http.MethodGet, issueAPIPath(repo, "issues")+"?state=open", nil, http.StatusOK, &openList)
	openByIndex := make(map[int64]issueListItemWithDependencies, len(openList.Items))
	for _, item := range openList.Items {
		openByIndex[item.Index] = item
	}
	assert.True(t, openByIndex[c].BlockedByOpen)
	assert.Equal(t, []int64{b}, []int64{openByIndex[c].Blockers[0].Index})
	assert.True(t, openByIndex[b].BlockedByOpen)

	var writerOpenList issueListWithDependencies
	writerClient.doJSON(http.MethodGet, issueAPIPath(repo, "issues")+"?state=open", nil, http.StatusOK, &writerOpenList)
	writerOpenByIndex := make(map[int64]issueListItemWithDependencies, len(writerOpenList.Items))
	for _, item := range writerOpenList.Items {
		writerOpenByIndex[item.Index] = item
	}
	assert.Equal(t, openByIndex[c].BlockedByOpen, writerOpenByIndex[c].BlockedByOpen)

	// Closing C as the second member is rejected with every open prerequisite.
	status, body = writerClient.do(http.MethodPut, issueAPIPath(repo, "issues", c, "closed"), map[string]any{})
	require.Equal(t, http.StatusConflict, status, "blocked close: %s", body)
	var blockedResp blockedCloseResponse
	require.NoError(t, json.Unmarshal(body, &blockedResp))
	assert.Equal(t, []int64{a, b}, []int64{blockedResp.Blockers[0].Index, blockedResp.Blockers[1].Index})
	assert.Contains(t, blockedResp.Error, "#1")
	assert.Contains(t, blockedResp.Error, "#2")
	var cAfter issueView
	ownerClient.doJSON(http.MethodGet, issueAPIPath(repo, "issues", c), nil, http.StatusOK, &cAfter)
	assert.False(t, cAfter.IsClosed)

	// Close A, then C is blocked only by B.
	status, body = ownerClient.do(http.MethodPut, issueAPIPath(repo, "issues", a, "closed"), map[string]any{})
	require.Equal(t, http.StatusNoContent, status, "close A: %s", body)
	status, body = writerClient.do(http.MethodPut, issueAPIPath(repo, "issues", c, "closed"), map[string]any{})
	require.Equal(t, http.StatusConflict, status)
	require.NoError(t, json.Unmarshal(body, &blockedResp))
	assert.Equal(t, []int64{b}, blockerIndexes(blockedResp.Blockers))

	// Two users concurrently close the same blocked issue E while its blocker
	// D stays open. Both must be rejected and E must stay open.
	d := issueCreate(t, ownerClient, repo, "D race blocker", "")
	e := issueCreate(t, ownerClient, repo, "E race blocked", "")
	require.Equal(t, int64(4), d)
	require.Equal(t, int64(5), e)
	status, body = addIssueBlocker(t, ownerClient, repo, e, d)
	require.Equal(t, http.StatusCreated, status, "%s", body)

	barrier := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan int, 2)
	closeE := func(c *client) {
		defer wg.Done()
		<-barrier
		st, _ := c.do(http.MethodPut, issueAPIPath(repo, "issues", e, "closed"), map[string]any{})
		results <- st
	}
	wg.Add(2)
	go closeE(ownerClient)
	go closeE(writerClient)
	close(barrier)
	wg.Wait()
	close(results)
	for st := range results {
		assert.Equal(t, http.StatusConflict, st, "concurrent close of blocked E")
	}
	var eAfter issueView
	ownerClient.doJSON(http.MethodGet, issueAPIPath(repo, "issues", e), nil, http.StatusOK, &eAfter)
	assert.False(t, eAfter.IsClosed)

	// Close the remaining prerequisites in order, then B and C close.
	for _, index := range []int64{b, d, e, c} {
		status, body = ownerClient.do(http.MethodPut, issueAPIPath(repo, "issues", index, "closed"), map[string]any{})
		require.Equal(t, http.StatusNoContent, status, "close #%d: %s", index, body)
	}

	// Reopen A. B and C keep their closed history but show the warning,
	// including the transitive warning on C.
	status, body = ownerClient.do(http.MethodDelete, issueAPIPath(repo, "issues", a, "closed"), map[string]any{})
	require.Equal(t, http.StatusNoContent, status, "reopen A: %s", body)
	var bDetail issueWithDependencies
	ownerClient.doJSON(http.MethodGet, issueAPIPath(repo, "issues", b), nil, http.StatusOK, &bDetail)
	assert.True(t, bDetail.IsClosed)
	require.NotNil(t, bDetail.Dependencies)
	assert.True(t, bDetail.Dependencies.BlockingWarning)
	var cDetailClosed issueWithDependencies
	ownerClient.doJSON(http.MethodGet, issueAPIPath(repo, "issues", c), nil, http.StatusOK, &cDetailClosed)
	assert.True(t, cDetailClosed.IsClosed)
	assert.True(t, cDetailClosed.Dependencies.BlockingWarning, "transitive reopen warning reaches C")

	var closedList issueListWithDependencies
	ownerClient.doJSON(http.MethodGet, issueAPIPath(repo, "issues")+"?state=closed", nil, http.StatusOK, &closedList)
	closedByIndex := make(map[int64]issueListItemWithDependencies, len(closedList.Items))
	for _, item := range closedList.Items {
		closedByIndex[item.Index] = item
	}
	assert.True(t, closedByIndex[b].BlockingWarning)
	assert.True(t, closedByIndex[c].IsClosed)

	// Relation removal route, then issue deletion cleans the relations.
	j := issueCreate(t, ownerClient, repo, "J throwaway blocker", "")
	k := issueCreate(t, ownerClient, repo, "K throwaway dependent", "")
	status, body = addIssueBlocker(t, ownerClient, repo, k, j)
	require.Equal(t, http.StatusCreated, status, "%s", body)
	status, body = ownerClient.do(http.MethodDelete, issueAPIPath(repo, "issues", k, "blockers", j), map[string]any{})
	require.Equal(t, http.StatusNoContent, status, "delete blocker relation: %s", body)
	kDeps := getIssueDependencies(t, ownerClient, repo, k)
	assert.Empty(t, kDeps.BlockedBy)

	// A writer cannot delete the issue; the owner can and the relation on the
	// blocker side is cleaned with the deleted issue.
	status, body = writerClient.do(http.MethodDelete, issueAPIPath(repo, "issues", a), map[string]any{})
	assert.Equal(t, http.StatusForbidden, status, "writer delete: %s", body)
	status, body = ownerClient.do(http.MethodDelete, issueAPIPath(repo, "issues", k), map[string]any{})
	require.Equal(t, http.StatusNoContent, status, "delete issue K: %s", body)
	status, _ = ownerClient.do(http.MethodGet, issueAPIPath(repo, "issues", k), nil)
	assert.Equal(t, http.StatusNotFound, status)
	jDeps := getIssueDependencies(t, ownerClient, repo, j)
	assert.Empty(t, jDeps.Blocks, "relation to deleted K is gone from J")

	// API v1 exposes the same relations and the same cycle and close guards.
	api := apiV1Client(t, owner)
	v1Path := apiV1RepoPath(repo, "/issues/"+apiV1Itoa(c)+"/blockers")
	var v1Deps struct {
		BlockedBy []dependencyView `json:"blocked_by"`
		Blocks    []dependencyView `json:"blocks"`
	}
	api.doJSON(http.MethodGet, v1Path, nil, http.StatusOK, &v1Deps)
	assert.Equal(t, []int64{b}, blockerIndexes(v1Deps.BlockedBy))
	status, body = api.do(http.MethodPost, apiV1RepoPath(repo, "/issues/"+apiV1Itoa(a)+"/blockers"),
		map[string]any{"blocker_index": c})
	assert.Equal(t, http.StatusConflict, status, "v1 cycle: %s", body)

	// v1 also creates and removes a relation, covering the DELETE route.
	v1JPath := apiV1RepoPath(repo, "/issues/"+apiV1Itoa(j)+"/blockers")
	status, body = api.do(http.MethodPost, v1JPath, map[string]any{"blocker_index": e})
	assert.Equal(t, http.StatusCreated, status, "v1 add relation for delete: %s", body)
	status, body = api.do(http.MethodDelete,
		apiV1RepoPath(repo, "/issues/"+apiV1Itoa(j)+"/blockers/"+apiV1Itoa(e)), map[string]any{})
	assert.Equal(t, http.StatusNoContent, status, "v1 delete blocker: %s", body)
	var v1JAfter struct {
		BlockedBy []dependencyView `json:"blocked_by"`
	}
	api.doJSON(http.MethodGet, v1JPath, nil, http.StatusOK, &v1JAfter)
	assert.Empty(t, v1JAfter.BlockedBy)
}

func blockerIndexes(blockers []dependencyView) []int64 {
	out := make([]int64, 0, len(blockers))
	for _, b := range blockers {
		out = append(out, b.Index)
	}
	return out
}
