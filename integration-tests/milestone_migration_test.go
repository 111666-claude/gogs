package integrationtests

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gogs.io/gogs/internal/database"
)

// This file verifies the milestone migration flow end to end: a repository
// milestone with two open issues and one closed issue, a preview that names
// exactly the two open issues, one concurrent change (one of the open issues is
// closed after the preview) that makes the confirmation conflict with no
// partial migration, a fresh preview and confirmation that moves the remaining
// open issue and closes the old milestone, and a repeated confirmation that
// sends no second notification round. It also checks that comments, labels and
// assignees survive and that the action requires write access.

type migrationMilestoneList struct {
	Items []struct {
		ID               int64  `json:"id"`
		Name             string `json:"name"`
		IsClosed         bool   `json:"isClosed"`
		OpenIssueCount   int    `json:"openIssueCount"`
		ClosedIssueCount int    `json:"closedIssueCount"`
	} `json:"items"`
	ViewerCanWrite bool `json:"viewerCanWrite"`
}

type migrationPreview struct {
	OldMilestone struct {
		ID       int64  `json:"id"`
		Name     string `json:"name"`
		IsClosed bool   `json:"isClosed"`
	} `json:"oldMilestone"`
	TargetMilestone struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"targetMilestone"`
	Version string `json:"version"`
	Items   []struct {
		IssueID int64  `json:"issueID"`
		Index   int64  `json:"index"`
		Title   string `json:"title"`
	} `json:"items"`
	OpenIssueCount   int `json:"openIssueCount"`
	ClosedIssueCount int `json:"closedIssueCount"`
}

type migrationConfirmResult struct {
	OldMilestoneID    int64   `json:"oldMilestoneID"`
	TargetMilestoneID int64   `json:"targetMilestoneID"`
	MovedCount        int     `json:"movedCount"`
	IssueIndexes      []int64 `json:"issueIndexes"`
}

type migrationConflictBody struct {
	Error   string           `json:"error"`
	Reason  string           `json:"reason"`
	Preview migrationPreview `json:"preview"`
}

type migrationWebhookPayload struct {
	Action string `json:"action"`
	Number int64  `json:"number"`
}

// createMigrationMilestone creates a milestone through the web API and returns
// its ID from the open list, since the create answer has no body.
func createMigrationMilestone(t *testing.T, c *client, repo *Repository, title string) int64 {
	t.Helper()
	status, body := c.do(http.MethodPost, issueAPIPath(repo, "milestones"), map[string]any{"title": title})
	require.Equal(t, http.StatusCreated, status, "create milestone %s: %s", title, body)

	var list migrationMilestoneList
	c.doJSON(http.MethodGet, issueAPIPath(repo, "milestones"), nil, http.StatusOK, &list)
	for _, item := range list.Items {
		if item.Name == title {
			return item.ID
		}
	}
	t.Fatalf("milestone %q not found in list: %+v", title, list.Items)
	return 0
}

func migrationPreviewPath(repo *Repository, oldID, targetID int64) string {
	return issueAPIPath(repo, "milestones", oldID, "migration-preview") + "?targetMilestoneID=" + apiV1Itoa(targetID)
}

// waitForMigrationDelivery reads webhook deliveries until one matching the
// action and issue number arrives, failing the test on timeout.
func waitForMigrationDelivery(t *testing.T, deliveries <-chan repoSettingsDelivery, action string, number int64) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var seen int
	for time.Now().Before(deadline) {
		select {
		case d := <-deliveries:
			seen++
			var payload migrationWebhookPayload
			if err := json.Unmarshal(d.Body, &payload); err == nil && payload.Action == action && payload.Number == number {
				return
			}
		case <-time.After(200 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for webhook %s issue #%d (consumed %d other deliveries)", action, number, seen)
}

// assertNoMigrationDeliveryFor waits briefly and fails if a delivery for the
// given action and issue arrives.
func assertNoMigrationDeliveryFor(t *testing.T, deliveries <-chan repoSettingsDelivery, action string, number int64) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case d := <-deliveries:
			var payload migrationWebhookPayload
			if err := json.Unmarshal(d.Body, &payload); err == nil && payload.Action == action && payload.Number == number {
				t.Fatalf("unexpected second webhook %s for issue #%d after duplicate confirmation", action, number)
			}
		case <-timer.C:
			return
		}
	}
}

func milestonedHookTaskCount(t *testing.T, repoID int64) int64 {
	t.Helper()
	var count int64
	require.NoError(t, gormDB.Model(&database.HookTask{}).
		Where("repo_id = ? AND payload_content LIKE ?", repoID, "%milestoned%").
		Count(&count).Error)
	return count
}

func TestMilestoneMigrationPreviewConfirm(t *testing.T) {
	t.Parallel()

	owner := seedUser(t, CreateUserOptions{})
	repo := seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true})
	ownerWeb := authenticatedClient(t, owner)

	oldName := UniqueName("quarter-old-")
	targetName := UniqueName("quarter-next-")
	oldID := createMigrationMilestone(t, ownerWeb, repo, oldName)
	targetID := createMigrationMilestone(t, ownerWeb, repo, targetName)

	// Two open issues and one closed issue on the old milestone.
	open1Index := issueCreate(t, ownerWeb, repo, "Open carry-over alpha "+UniqueName(""), "Details alpha")
	open2Index := issueCreate(t, ownerWeb, repo, "Open carry-over beta "+UniqueName(""), "Details beta")
	closedIndex := issueCreate(t, ownerWeb, repo, "Already finished gamma "+UniqueName(""), "Details gamma")
	for _, index := range []int64{open1Index, open2Index, closedIndex} {
		status, body := ownerWeb.do(http.MethodPut, issueAPIPath(repo, "issues", index, "milestone"), map[string]any{"id": oldID})
		require.Equal(t, http.StatusNoContent, status, "assign issue #%d to old milestone: %s", index, body)
	}
	status, body := ownerWeb.do(http.MethodPut, issueAPIPath(repo, "issues", closedIndex, "closed"), map[string]any{})
	require.Equal(t, http.StatusNoContent, status, "close gamma: %s", body)

	open1, err := database.Handle.Issues().GetByIndex(t.Context(), repo.ID, open1Index)
	require.NoError(t, err)
	open2, err := database.Handle.Issues().GetByIndex(t.Context(), repo.ID, open2Index)
	require.NoError(t, err)

	// Labels, assignees and a comment are attached to the moving issues and
	// must survive the migration untouched.
	var label struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	labelName := UniqueName("carry-label-")
	status, body = ownerWeb.do(http.MethodPost, issueAPIPath(repo, "labels"), map[string]any{"name": labelName, "color": "#123456"})
	require.Equal(t, http.StatusCreated, status, "create label: %s", body)
	var labelsList struct {
		Items []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"items"`
	}
	ownerWeb.doJSON(http.MethodGet, issueAPIPath(repo, "labels"), nil, http.StatusOK, &labelsList)
	for _, item := range labelsList.Items {
		if item.Name == labelName {
			label.ID = item.ID
			label.Name = item.Name
		}
	}
	require.NotZero(t, label.ID)
	for _, index := range []int64{open1Index, open2Index} {
		status, body = ownerWeb.do(http.MethodPut, issueAPIPath(repo, "issues", index, "labels"), map[string]any{"ids": []int64{label.ID}})
		require.Equal(t, http.StatusNoContent, status, "attach label to #%d: %s", index, body)
	}
	status, body = ownerWeb.do(http.MethodPut, issueAPIPath(repo, "issues", open2Index, "assignee"), map[string]any{"id": owner.ID})
	require.Equal(t, http.StatusNoContent, status, "assign open2 to owner: %s", body)
	commentText := "A comment that must survive the migration " + UniqueName("comment-")
	var createdComment struct {
		ID int64 `json:"id"`
	}
	ownerWeb.doJSON(http.MethodPost, issueAPIPath(repo, "issues", open2Index, "comments"), map[string]any{"content": commentText}, http.StatusCreated, &createdComment)
	require.Positive(t, createdComment.ID)

	// A webhook subscribed to issue events records the notification round. It
	// is created after the setup moves, so only the later close and migration
	// events are observed.
	hookURL, deliveries := repoSettingsWebhookReceiver(t)
	hookPath := repoSettingsAPIPath(repo, "/settings/hooks")
	status, body = ownerWeb.do(http.MethodPost, hookPath, map[string]any{
		"type":         "gogs",
		"url":          hookURL,
		"contentType":  "json",
		"events":       "choose_events",
		"chosenEvents": map[string]bool{"issues": true},
		"active":       true,
	})
	require.Equal(t, http.StatusCreated, status, "create issues webhook: %s", body)

	// The preview names exactly the two open issues and excludes the closed one.
	var preview migrationPreview
	ownerWeb.doJSON(http.MethodGet, migrationPreviewPath(repo, oldID, targetID), nil, http.StatusOK, &preview)
	assert.Equal(t, oldID, preview.OldMilestone.ID)
	assert.Equal(t, oldName, preview.OldMilestone.Name)
	assert.Equal(t, targetID, preview.TargetMilestone.ID)
	assert.Equal(t, targetName, preview.TargetMilestone.Name)
	assert.True(t, len(preview.Version) > len("mp1-"), "preview version must be an opaque token")
	require.Equal(t, 2, preview.OpenIssueCount)
	require.Equal(t, 1, preview.ClosedIssueCount)
	require.Len(t, preview.Items, 2)
	assert.ElementsMatch(t, []int64{open1Index, open2Index}, []int64{preview.Items[0].Index, preview.Items[1].Index})
	assert.ElementsMatch(t, []int64{open1.ID, open2.ID}, []int64{preview.Items[0].IssueID, preview.Items[1].IssueID})

	// The one concurrent change: another actor closes open1 after the preview.
	status, body = ownerWeb.do(http.MethodPut, issueAPIPath(repo, "issues", open1Index, "closed"), map[string]any{})
	require.Equal(t, http.StatusNoContent, status, "concurrent close open1: %s", body)
	waitForMigrationDelivery(t, deliveries, "closed", open1Index)

	// Confirming the stale preview conflicts and must not migrate anything.
	status, body = ownerWeb.do(http.MethodPost, issueAPIPath(repo, "milestones", oldID, "migrate"), map[string]any{
		"targetMilestoneID": targetID,
		"version":           preview.Version,
	})
	require.Equal(t, http.StatusConflict, status, "stale confirm: %s", body)
	var conflict migrationConflictBody
	require.NoError(t, json.Unmarshal(body, &conflict))
	assert.Equal(t, "preview_changed", conflict.Reason)
	require.Len(t, conflict.Preview.Items, 1, "conflict carries the current preview")
	assert.Equal(t, open2Index, conflict.Preview.Items[0].Index)
	assert.NotEqual(t, preview.Version, conflict.Preview.Version)

	// Atomic no-partial-migration set: open1 stays on the old milestone as
	// closed, open2 stays open on the old milestone, gamma stays closed on it.
	gotOpen1, err := database.Handle.Issues().GetByIndex(t.Context(), repo.ID, open1Index)
	require.NoError(t, err)
	assert.Equal(t, oldID, gotOpen1.MilestoneID)
	assert.True(t, gotOpen1.IsClosed)
	gotOpen2, err := database.Handle.Issues().GetByIndex(t.Context(), repo.ID, open2Index)
	require.NoError(t, err)
	assert.Equal(t, oldID, gotOpen2.MilestoneID)
	assert.False(t, gotOpen2.IsClosed)
	gotClosed, err := database.Handle.Issues().GetByIndex(t.Context(), repo.ID, closedIndex)
	require.NoError(t, err)
	assert.Equal(t, oldID, gotClosed.MilestoneID)
	assert.True(t, gotClosed.IsClosed)
	oldMilestone, err := database.Handle.Milestones().GetByID(t.Context(), repo.ID, oldID)
	require.NoError(t, err)
	assert.False(t, oldMilestone.IsClosed, "conflict must leave the old milestone open")
	targetMilestone, err := database.Handle.Milestones().GetByID(t.Context(), repo.ID, targetID)
	require.NoError(t, err)
	assert.Equal(t, 0, targetMilestone.NumIssues)

	// Re-preview and confirm the updated version: only open2 moves.
	var fresh migrationPreview
	ownerWeb.doJSON(http.MethodGet, migrationPreviewPath(repo, oldID, targetID), nil, http.StatusOK, &fresh)
	require.Len(t, fresh.Items, 1)
	assert.Equal(t, open2Index, fresh.Items[0].Index)
	assert.Equal(t, conflict.Preview.Version, fresh.Version, "the conflict payload is the fresh preview")

	var result migrationConfirmResult
	ownerWeb.doJSON(http.MethodPost, issueAPIPath(repo, "milestones", oldID, "migrate"), map[string]any{
		"targetMilestoneID": targetID,
		"version":           fresh.Version,
	}, http.StatusOK, &result)
	assert.Equal(t, oldID, result.OldMilestoneID)
	assert.Equal(t, targetID, result.TargetMilestoneID)
	assert.Equal(t, 1, result.MovedCount)
	assert.Equal(t, []int64{open2Index}, result.IssueIndexes)

	// Exactly one milestoned notification round for the moved issue.
	waitForMigrationDelivery(t, deliveries, "milestoned", open2Index)
	assert.Equal(t, int64(1), milestonedHookTaskCount(t, repo.ID), "one milestoned hook task for the migration")

	// Final set: open2 on the successor; the concurrently closed alpha and the
	// originally closed gamma remain on the now-closed old milestone.
	movedOpen2, err := database.Handle.Issues().GetByIndex(t.Context(), repo.ID, open2Index)
	require.NoError(t, err)
	assert.Equal(t, targetID, movedOpen2.MilestoneID)
	assert.False(t, movedOpen2.IsClosed)
	afterOpen1, err := database.Handle.Issues().GetByIndex(t.Context(), repo.ID, open1Index)
	require.NoError(t, err)
	assert.Equal(t, oldID, afterOpen1.MilestoneID)
	assert.True(t, afterOpen1.IsClosed)
	afterClosed, err := database.Handle.Issues().GetByIndex(t.Context(), repo.ID, closedIndex)
	require.NoError(t, err)
	assert.Equal(t, oldID, afterClosed.MilestoneID)

	oldMilestone, err = database.Handle.Milestones().GetByID(t.Context(), repo.ID, oldID)
	require.NoError(t, err)
	assert.True(t, oldMilestone.IsClosed, "the old milestone is closed after confirmation")
	assert.NotZero(t, oldMilestone.ClosedDateUnix)
	targetMilestone, err = database.Handle.Milestones().GetByID(t.Context(), repo.ID, targetID)
	require.NoError(t, err)
	assert.False(t, targetMilestone.IsClosed)
	assert.Equal(t, 1, targetMilestone.NumIssues)
	assert.Equal(t, 0, targetMilestone.NumClosedIssues)
	oldMilestone, err = database.Handle.Milestones().GetByID(t.Context(), repo.ID, oldID)
	require.NoError(t, err)
	assert.Equal(t, 2, oldMilestone.NumIssues, "the old milestone keeps the two closed issues")
	assert.Equal(t, 2, oldMilestone.NumClosedIssues)

	// Comments, labels and assignees of the moved issue are unchanged.
	require.NoError(t, database.Handle.Issues().LoadAttributes(t.Context(), movedOpen2))
	require.Len(t, movedOpen2.Labels, 1)
	assert.Equal(t, label.ID, movedOpen2.Labels[0].ID)
	require.NotNil(t, movedOpen2.Assignee)
	assert.Equal(t, owner.ID, movedOpen2.Assignee.ID)
	var commentCount int64
	require.NoError(t, gormDB.Model(&database.Comment{}).Where("issue_id = ?", open2.ID).Count(&commentCount).Error)
	assert.Equal(t, int64(1), commentCount)
	var storedComment database.Comment
	require.NoError(t, gormDB.Where("issue_id = ?", open2.ID).First(&storedComment).Error)
	assert.Equal(t, commentText, storedComment.Content)
	// The label on the issue left behind is untouched as well.
	afterOpen1 = mustLoadIssue(t, repo.ID, open1Index)
	require.Len(t, afterOpen1.Labels, 1)
	assert.Equal(t, label.ID, afterOpen1.Labels[0].ID)

	// A duplicate confirmation is a conflict and produces no second round.
	status, body = ownerWeb.do(http.MethodPost, issueAPIPath(repo, "milestones", oldID, "migrate"), map[string]any{
		"targetMilestoneID": targetID,
		"version":           fresh.Version,
	})
	assert.Equal(t, http.StatusConflict, status, "duplicate confirm: %s", body)
	assertNoMigrationDeliveryFor(t, deliveries, "milestoned", open2Index)
	assert.Equal(t, int64(1), milestonedHookTaskCount(t, repo.ID), "duplicate confirmation must not add a hook task")

	// The milestone list reflects the new state on both tabs: the old milestone
	// is gone from the open tab and the successor is the only open one.
	var openList migrationMilestoneList
	ownerWeb.doJSON(http.MethodGet, issueAPIPath(repo, "milestones")+"?state=open", nil, http.StatusOK, &openList)
	require.Len(t, openList.Items, 1)
	assert.Equal(t, targetID, openList.Items[0].ID, "the successor stays on the open tab")
	assert.Equal(t, 1, openList.Items[0].OpenIssueCount)
	var closedList migrationMilestoneList
	ownerWeb.doJSON(http.MethodGet, issueAPIPath(repo, "milestones")+"?state=closed", nil, http.StatusOK, &closedList)
	require.Len(t, closedList.Items, 1)
	assert.Equal(t, oldID, closedList.Items[0].ID)
	assert.Equal(t, 2, closedList.Items[0].ClosedIssueCount)
}

func mustLoadIssue(t *testing.T, repoID, index int64) *database.Issue {
	t.Helper()
	issue, err := database.Handle.Issues().GetByIndex(t.Context(), repoID, index)
	require.NoError(t, err)
	return issue
}

func TestMilestoneMigrationAccessAndValidation(t *testing.T) {
	t.Parallel()

	owner := seedUser(t, CreateUserOptions{})
	member := seedUser(t, CreateUserOptions{})
	outsider := seedUser(t, CreateUserOptions{})
	repo := seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true})
	ownerWeb := authenticatedClient(t, owner)
	memberWeb := authenticatedClient(t, member)
	outsiderWeb := authenticatedClient(t, outsider)
	anonWeb := newClient(t)

	oldID := createMigrationMilestone(t, ownerWeb, repo, UniqueName("access-old-"))
	targetID := createMigrationMilestone(t, ownerWeb, repo, UniqueName("access-next-"))
	index := issueCreate(t, ownerWeb, repo, "Access check issue "+UniqueName(""), "")
	status, body := ownerWeb.do(http.MethodPut, issueAPIPath(repo, "issues", index, "milestone"), map[string]any{"id": oldID})
	require.Equal(t, http.StatusNoContent, status, "assign issue: %s", body)

	previewPath := migrationPreviewPath(repo, oldID, targetID)
	confirmPath := issueAPIPath(repo, "milestones", oldID, "migrate")

	t.Run("authentication and write permission", func(t *testing.T) {
		// Anonymous callers are rejected by the authenticated writer group.
		status, _ = anonWeb.do(http.MethodGet, previewPath, nil)
		assert.Equal(t, http.StatusUnauthorized, status)
		status, body = anonWeb.do(http.MethodPost, confirmPath, map[string]any{"targetMilestoneID": targetID, "version": "x"})
		assert.Equal(t, http.StatusUnauthorized, status, "anon confirm: %s", body)

		// An authenticated reader who is not a collaborator gets 404, like the
		// rest of the writer-only milestone API.
		status, body = outsiderWeb.do(http.MethodGet, previewPath, nil)
		assert.Equal(t, http.StatusNotFound, status, "reader preview: %s", body)
		status, body = outsiderWeb.do(http.MethodPost, confirmPath, map[string]any{"targetMilestoneID": targetID, "version": "x"})
		assert.Equal(t, http.StatusNotFound, status, "reader confirm: %s", body)

		// Adding the user as a write collaborator re-evaluates permission on the
		// next request and lets them preview.
		status, body = ownerWeb.do(http.MethodPost,
			"/api/web/"+repo.Owner+"/"+repo.Name+"/settings/collaborators",
			map[string]any{"username": member.Name})
		require.Equal(t, http.StatusCreated, status, "add collaborator: %s", body)
		var preview migrationPreview
		memberWeb.doJSON(http.MethodGet, previewPath, nil, http.StatusOK, &preview)
		assert.Equal(t, 1, preview.OpenIssueCount)
	})

	t.Run("request validation", func(t *testing.T) {
		// Missing target on the preview.
		status, body = ownerWeb.do(http.MethodGet, issueAPIPath(repo, "milestones", oldID, "migration-preview"), nil)
		assert.Equal(t, http.StatusBadRequest, status, "missing target: %s", body)
		assert.Contains(t, string(body), "targetMilestoneID")

		// A target that does not exist in the repository.
		status, body = ownerWeb.do(http.MethodGet, migrationPreviewPath(repo, oldID, 999999), nil)
		assert.Equal(t, http.StatusBadRequest, status, "unknown target: %s", body)

		// The successor cannot be the old milestone itself.
		status, body = ownerWeb.do(http.MethodGet, migrationPreviewPath(repo, oldID, oldID), nil)
		assert.Equal(t, http.StatusBadRequest, status, "same target: %s", body)

		// A valid preview with a tampered version conflicts.
		var preview migrationPreview
		ownerWeb.doJSON(http.MethodGet, previewPath, nil, http.StatusOK, &preview)
		status, body = ownerWeb.do(http.MethodPost, confirmPath, map[string]any{
			"targetMilestoneID": targetID,
			"version":           preview.Version + "tampered",
		})
		assert.Equal(t, http.StatusConflict, status, "tampered version: %s", body)

		// A second repository's milestone is not a valid successor.
		otherRepo := seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true})
		otherTarget := createMigrationMilestone(t, ownerWeb, otherRepo, UniqueName("other-repo-milestone-"))
		status, body = ownerWeb.do(http.MethodGet, migrationPreviewPath(repo, oldID, otherTarget), nil)
		assert.Equal(t, http.StatusBadRequest, status, "cross-repo target: %s", body)
	})
}
