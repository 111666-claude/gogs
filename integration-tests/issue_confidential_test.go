package integrationtests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gogs.io/gogs/internal/database"
)

// This file verifies the confidential issue feature end to end: three users
// (the repository owner and maintainer, the reporter, and a write collaborator),
// two issues (one confidential security report and one ordinary issue), and one
// permission revocation. It checks the visible set on the web API lists, direct
// issue URLs, global search, issue suggestions, the v1 API and the activity
// feed, before and after the revocation, and then the maintainer-confirmed
// un-confidential action with its single notification.

type issueConfidentialRow struct {
	Index          int64  `json:"index"`
	Title          string `json:"title"`
	IsConfidential bool   `json:"isConfidential"`
}

type issueConfidentialList struct {
	Items     []issueConfidentialRow `json:"items"`
	OpenCount int64                  `json:"openCount"`
}

type issueConfidentialDetail struct {
	Index          int64  `json:"index"`
	Title          string `json:"title"`
	IsConfidential bool   `json:"isConfidential"`
	ViewerCanWrite bool   `json:"viewerCanWrite"`
	ViewerCanEdit  bool   `json:"viewerCanEdit"`
}

type issueConfidentialSearch struct {
	Items []struct {
		Repo  string `json:"repo"`
		Index int64  `json:"index"`
		Title string `json:"title"`
	} `json:"items"`
}

type issueConfidentialSuggestions struct {
	Items []struct {
		Index int64  `json:"index"`
		Title string `json:"title"`
	} `json:"items"`
}

type issueConfidentialAPI struct {
	Number       int64  `json:"number"`
	Title        string `json:"title"`
	Confidential bool   `json:"confidential"`
}

type confidentialScenario struct {
	owner    *User
	reporter *User
	member   *User
	repo     *Repository

	secretToken string
	secretTitle string
	publicTitle string
	secretIndex int64
	publicIndex int64

	ownerWeb    *client
	reporterWeb *client
	memberWeb   *client
	anonWeb     *client

	ownerAPI    *client
	reporterAPI *client
	memberAPI   *client
}

func setupConfidentialScenario(t *testing.T) *confidentialScenario {
	t.Helper()

	owner := seedUser(t, CreateUserOptions{})
	reporter := seedUser(t, CreateUserOptions{})
	member := seedUser(t, CreateUserOptions{})
	s := &confidentialScenario{
		owner:    owner,
		reporter: reporter,
		member:   member,
		repo:     seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true}),
	}
	s.ownerWeb = authenticatedClient(t, s.owner)
	s.reporterWeb = authenticatedClient(t, s.reporter)
	s.memberWeb = authenticatedClient(t, s.member)
	s.anonWeb = newClient(t)
	s.ownerAPI = apiV1Client(t, s.owner)
	s.reporterAPI = apiV1Client(t, s.reporter)
	s.memberAPI = apiV1Client(t, s.member)

	s.secretToken = UniqueName("zephyr-secret-")
	s.secretTitle = "Confidential security report " + s.secretToken
	s.publicTitle = "Ordinary report " + UniqueName("zephyr-public-")

	// The owner and the reporter watch the repository, so the lift announces to
	// a fixed audience of two watchers plus the acting maintainer.
	for _, c := range []*client{s.ownerWeb, s.reporterWeb} {
		status, _, body := c.doRaw(http.MethodPost, "/api/web/"+s.repo.Owner+"/"+s.repo.Name+"/watch", "application/json", nil)
		require.Equal(t, http.StatusOK, status, "watch: %s", body)
	}

	var created struct {
		Index int64 `json:"index"`
	}
	s.reporterWeb.doJSON(http.MethodPost, issueAPIPath(s.repo, "issues"), map[string]any{
		"title":          s.secretTitle,
		"content":        "Secret details of the vulnerability " + s.secretToken,
		"isConfidential": true,
	}, http.StatusCreated, &created)
	require.Positive(t, created.Index)
	s.secretIndex = created.Index

	s.publicIndex = issueCreate(t, s.ownerWeb, s.repo, s.publicTitle, "Public details")

	// The third user is a collaborator with write access, i.e. handling
	// permission for issues.
	status, body := s.ownerWeb.do(http.MethodPost,
		"/api/web/"+s.repo.Owner+"/"+s.repo.Name+"/settings/collaborators",
		map[string]any{"username": s.member.Name})
	require.Equal(t, http.StatusCreated, status, "add collaborator: %s", body)

	return s
}

func (s *confidentialScenario) webIssueListTitles(t *testing.T, c *client) ([]string, int64, []issueConfidentialRow) {
	t.Helper()
	var list issueConfidentialList
	c.doJSON(http.MethodGet, issueAPIPath(s.repo, "issues"), nil, http.StatusOK, &list)
	titles := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		titles = append(titles, item.Title)
	}
	return titles, list.OpenCount, list.Items
}

func (s *confidentialScenario) webIssueDetail(t *testing.T, c *client, index int64) (int, issueConfidentialDetail, []byte) {
	t.Helper()
	status, body := c.do(http.MethodGet, issueAPIPath(s.repo, "issues", index), nil)
	var detail issueConfidentialDetail
	if status == http.StatusOK {
		require.NoError(t, json.Unmarshal(body, &detail))
	}
	return status, detail, body
}

func (s *confidentialScenario) webSearchIndexes(t *testing.T, c *client, keyword string) []int64 {
	t.Helper()
	var resp issueConfidentialSearch
	c.doJSON(http.MethodGet, "/api/web/search/issues?q="+url.QueryEscape(keyword), nil, http.StatusOK, &resp)
	indexes := make([]int64, 0, len(resp.Items))
	for _, item := range resp.Items {
		if item.Repo == s.repo.Owner+"/"+s.repo.Name {
			indexes = append(indexes, item.Index)
		}
	}
	return indexes
}

func (s *confidentialScenario) webSuggestionIndexes(t *testing.T, c *client, keyword string) (int, []int64, []byte) {
	t.Helper()
	path := "/api/web/" + s.repo.Owner + "/" + s.repo.Name + "/suggestions/issues?q=" + url.QueryEscape(keyword)
	status, body := c.do(http.MethodGet, path, nil)
	if status != http.StatusOK {
		return status, nil, body
	}
	var resp issueConfidentialSuggestions
	require.NoError(t, json.Unmarshal(body, &resp))
	indexes := make([]int64, 0, len(resp.Items))
	for _, item := range resp.Items {
		indexes = append(indexes, item.Index)
	}
	return status, indexes, body
}

// webHeaderOpenIssueCount returns the open issue count of the repository
// header tab badge as seen by the client.
func (s *confidentialScenario) webHeaderOpenIssueCount(t *testing.T, c *client) int {
	t.Helper()
	var header struct {
		OpenIssueCount int `json:"openIssueCount"`
	}
	c.doJSON(http.MethodGet, "/api/web/"+s.repo.Owner+"/"+s.repo.Name+"/header", nil, http.StatusOK, &header)
	return header.OpenIssueCount
}

func (s *confidentialScenario) apiIssueNumbers(t *testing.T, c *client) ([]int64, map[int64]bool) {
	t.Helper()
	var issues []issueConfidentialAPI
	c.doJSON(http.MethodGet, apiV1RepoPath(s.repo, "/issues"), nil, http.StatusOK, &issues)
	numbers := make([]int64, 0, len(issues))
	confidential := make(map[int64]bool, len(issues))
	for _, issue := range issues {
		numbers = append(numbers, issue.Number)
		confidential[issue.Number] = issue.Confidential
	}
	return numbers, confidential
}

func (s *confidentialScenario) assertActivityHasSecret(t *testing.T, c *client, username string, want bool) {
	t.Helper()
	status, body := c.do(http.MethodGet, "/api/web/users/"+username+"/activity", nil)
	require.Equal(t, http.StatusOK, status, "activity: %s", body)
	if want {
		assert.Contains(t, string(body), s.secretTitle, "authorized viewer should see the confidential issue in activity")
	} else {
		assert.NotContains(t, string(body), s.secretTitle, "activity must not reveal the confidential title")
		assert.NotContains(t, string(body), s.secretToken, "activity must not reveal the confidential token")
	}
}

func TestIssueConfidentialVisibility(t *testing.T) {
	t.Parallel()

	s := setupConfidentialScenario(t)

	secretPath := issueAPIPath(s.repo, "issues", s.secretIndex)

	// The visible-set matrix before the revocation: the owner and the reporter
	// and the write collaborator all see both issues; the anonymous visitor
	// sees only the ordinary one.
	t.Run("before revocation", func(t *testing.T) {
		anonTitles, anonOpen, anonRows := s.webIssueListTitles(t, s.anonWeb)
		assert.ElementsMatch(t, []string{s.publicTitle}, anonTitles)
		assert.Equal(t, int64(1), anonOpen)
		assert.Equal(t, 1, s.webHeaderOpenIssueCount(t, s.anonWeb), "header badge must not count the hidden issue")
		for _, row := range anonRows {
			assert.False(t, row.IsConfidential)
		}

		for name, c := range map[string]*client{
			"owner":    s.ownerWeb,
			"reporter": s.reporterWeb,
			"member":   s.memberWeb,
		} {
			t.Run("list-"+name, func(t *testing.T) {
				titles, open, rows := s.webIssueListTitles(t, c)
				assert.ElementsMatch(t, []string{s.secretTitle, s.publicTitle}, titles)
				assert.Equal(t, int64(2), open)
				assert.Equal(t, 2, s.webHeaderOpenIssueCount(t, c), "header badge for %s", name)
				var foundConfidential bool
				for _, row := range rows {
					if row.Index == s.secretIndex {
						foundConfidential = true
						assert.True(t, row.IsConfidential)
					}
				}
				assert.True(t, foundConfidential, "confidential row must be flagged in the list payload")
			})
		}

		// Direct URL probing: the confidential issue is a 404 for the anonymous
		// visitor and a full view for the three users.
		status, _, body := s.webIssueDetail(t, s.anonWeb, s.secretIndex)
		assert.Equal(t, http.StatusNotFound, status, "anonymous direct access: %s", body)
		assert.NotContains(t, string(body), s.secretTitle)
		status, _, body = s.webIssueDetail(t, s.anonWeb, s.publicIndex)
		assert.Equal(t, http.StatusOK, status, "ordinary issue must stay public: %s", body)

		for name, c := range map[string]*client{
			"owner":    s.ownerWeb,
			"reporter": s.reporterWeb,
			"member":   s.memberWeb,
		} {
			status, detail, body := s.webIssueDetail(t, c, s.secretIndex)
			require.Equal(t, http.StatusOK, status, "%s direct access: %s", name, body)
			assert.True(t, detail.IsConfidential)
			assert.Equal(t, s.secretTitle, detail.Title)
		}
		// The reporter can edit their report but the write collaborator has the
		// handling flag as well.
		_, reporterDetail, _ := s.webIssueDetail(t, s.reporterWeb, s.secretIndex)
		assert.True(t, reporterDetail.ViewerCanEdit)
		_, memberDetail, _ := s.webIssueDetail(t, s.memberWeb, s.secretIndex)
		assert.True(t, memberDetail.ViewerCanWrite)

		// Search and suggestions hide the confidential issue from anonymous
		// visitors and return it to the authorized users.
		assert.NotContains(t, s.webSearchIndexes(t, s.anonWeb, s.secretToken), s.secretIndex)
		assert.Contains(t, s.webSearchIndexes(t, s.anonWeb, "zephyr-public"), s.publicIndex)
		for name, c := range map[string]*client{
			"owner":    s.ownerWeb,
			"reporter": s.reporterWeb,
			"member":   s.memberWeb,
		} {
			assert.Contains(t, s.webSearchIndexes(t, c, s.secretToken), s.secretIndex, "search for %s", name)
			status, indexes, body := s.webSuggestionIndexes(t, c, s.secretToken)
			require.Equal(t, http.StatusOK, status, "suggestions for %s: %s", name, body)
			assert.Contains(t, indexes, s.secretIndex, "suggestions for %s", name)
		}
		status, indexes, _ := s.webSuggestionIndexes(t, s.anonWeb, s.secretToken)
		// Suggestions require an authenticated session in this build; an
		// anonymous caller is rejected rather than shown the title.
		assert.True(t, status == http.StatusUnauthorized || (status == http.StatusOK && !containsIndex(indexes, s.secretIndex)))

		// The v1 API carries the same visible set and the confidential flag.
		for name, c := range map[string]*client{
			"owner":    s.ownerAPI,
			"reporter": s.reporterAPI,
			"member":   s.memberAPI,
		} {
			numbers, confidential := s.apiIssueNumbers(t, c)
			assert.ElementsMatch(t, []int64{s.secretIndex, s.publicIndex}, numbers, "v1 list for %s", name)
			assert.True(t, confidential[s.secretIndex], "v1 confidential flag for %s", name)

			status, body := c.do(http.MethodGet, apiV1RepoPath(s.repo, "/issues/"+apiV1Itoa(s.secretIndex)), nil)
			assert.Equal(t, http.StatusOK, status, "v1 direct for %s: %s", name, body)
		}
		// The v1 repository issue routes require a token in this build, so an
		// unauthenticated caller gets 401 and learns nothing.
		anonAPI := newClient(t)
		status, body = anonAPI.do(http.MethodGet, apiV1RepoPath(s.repo, "/issues"), nil)
		assert.Equal(t, http.StatusUnauthorized, status, "anonymous v1 list: %s", body)

		// The reporter's own dashboard activity names the confidential event,
		// while the reporter's public profile activity must not reveal it to
		// the anonymous visitor or to the collaborator.
		s.assertActivityHasSecret(t, s.reporterWeb, s.reporter.Name, true)
		s.assertActivityHasSecret(t, s.anonWeb, s.reporter.Name, false)
		s.assertActivityHasSecret(t, s.memberWeb, s.reporter.Name, false)
	})

	// The one permission revocation: the owner removes the write collaborator.
	status, _, body := s.ownerWeb.doRaw(http.MethodDelete,
		"/api/web/"+s.repo.Owner+"/"+s.repo.Name+"/settings/collaborators/"+s.member.Name,
		"application/json", nil)
	require.Equal(t, http.StatusNoContent, status, "revoke collaborator: %s", body)

	t.Run("after revocation", func(t *testing.T) {
		// Access is re-evaluated on the next request: the former collaborator
		// is now an ordinary authenticated reader of the public repository.
		memberTitles, memberOpen, _ := s.webIssueListTitles(t, s.memberWeb)
		assert.ElementsMatch(t, []string{s.publicTitle}, memberTitles)
		assert.Equal(t, int64(1), memberOpen)
		assert.Equal(t, 1, s.webHeaderOpenIssueCount(t, s.memberWeb), "header badge after revocation")

		status, _, body := s.webIssueDetail(t, s.memberWeb, s.secretIndex)
		assert.Equal(t, http.StatusNotFound, status, "revoked member direct access: %s", body)
		assert.NotContains(t, string(body), s.secretTitle)

		assert.NotContains(t, s.webSearchIndexes(t, s.memberWeb, s.secretToken), s.secretIndex)
		status, indexes, body := s.webSuggestionIndexes(t, s.memberWeb, s.secretToken)
		require.Equal(t, http.StatusOK, status, "suggestions after revocation: %s", body)
		assert.NotContains(t, indexes, s.secretIndex)

		numbers, confidential := s.apiIssueNumbers(t, s.memberAPI)
		assert.ElementsMatch(t, []int64{s.publicIndex}, numbers)
		assert.False(t, confidential[s.secretIndex])
		status, body = s.memberAPI.do(http.MethodGet, apiV1RepoPath(s.repo, "/issues/"+apiV1Itoa(s.secretIndex)), nil)
		assert.Equal(t, http.StatusNotFound, status, "revoked member v1 direct: %s", body)

		s.assertActivityHasSecret(t, s.memberWeb, s.reporter.Name, false)

		// The owner and the reporter keep their access.
		ownerTitles, _, _ := s.webIssueListTitles(t, s.ownerWeb)
		assert.ElementsMatch(t, []string{s.secretTitle, s.publicTitle}, ownerTitles)
		reporterTitles, _, _ := s.webIssueListTitles(t, s.reporterWeb)
		assert.ElementsMatch(t, []string{s.secretTitle, s.publicTitle}, reporterTitles)
	})

	// Lifting confidentiality requires a maintainer and an explicit
	// confirmation, and publishes exactly one announcement.
	t.Run("make public requires confirmation", func(t *testing.T) {
		makePublicPath := secretPath + "/make-public"

		// The reporter is the poster but not a writer: 403 even with confirm.
		status, body := s.reporterWeb.do(http.MethodPost, makePublicPath, map[string]any{"confirm": true})
		assert.Equal(t, http.StatusForbidden, status, "reporter lift: %s", body)

		// A maintainer without the confirmation flag is rejected.
		status, body = s.ownerWeb.do(http.MethodPost, makePublicPath, map[string]any{})
		assert.Equal(t, http.StatusBadRequest, status, "missing confirm: %s", body)
		assert.Contains(t, string(body), "confirm")

		// Anonymous callers cannot reach the action.
		status, _ = s.anonWeb.do(http.MethodPost, makePublicPath, map[string]any{"confirm": true})
		assert.Equal(t, http.StatusUnauthorized, status)
	})

	t.Run("make public publishes once", func(t *testing.T) {
		makePublicPath := secretPath + "/make-public"
		status, body := s.ownerWeb.do(http.MethodPost, makePublicPath, map[string]any{"confirm": true})
		require.Equal(t, http.StatusNoContent, status, "lift: %s", body)

		// The issue is now ordinary and visible to everyone, including the
		// revoked collaborator and the anonymous visitor, on every surface.
		anonTitles, anonOpen, _ := s.webIssueListTitles(t, s.anonWeb)
		assert.ElementsMatch(t, []string{s.secretTitle, s.publicTitle}, anonTitles)
		assert.Equal(t, int64(2), anonOpen)
		assert.Equal(t, 2, s.webHeaderOpenIssueCount(t, s.anonWeb), "header badge after lift")
		status, detail, body := s.webIssueDetail(t, s.anonWeb, s.secretIndex)
		require.Equal(t, http.StatusOK, status, "anon detail after lift: %s", body)
		assert.False(t, detail.IsConfidential)

		memberTitles, _, _ := s.webIssueListTitles(t, s.memberWeb)
		assert.ElementsMatch(t, []string{s.secretTitle, s.publicTitle}, memberTitles)
		status, detail, body = s.webIssueDetail(t, s.memberWeb, s.secretIndex)
		require.Equal(t, http.StatusOK, status, "revoked member detail after lift: %s", body)
		assert.False(t, detail.IsConfidential)

		assert.Contains(t, s.webSearchIndexes(t, s.anonWeb, s.secretToken), s.secretIndex)
		status, indexes, _ := s.webSuggestionIndexes(t, s.anonWeb, s.secretToken)
		if status == http.StatusOK {
			assert.Contains(t, indexes, s.secretIndex)
		}

		// The v1 API now reports both issues as ordinary to the revoked
		// collaborator's token.
		numbers, confidential := s.apiIssueNumbers(t, s.memberAPI)
		assert.ElementsMatch(t, []int64{s.secretIndex, s.publicIndex}, numbers)
		assert.False(t, confidential[s.secretIndex])
		status, body = s.memberAPI.do(http.MethodGet, apiV1RepoPath(s.repo, "/issues/"+apiV1Itoa(s.secretIndex)), nil)
		require.Equal(t, http.StatusOK, status, "member v1 detail after lift: %s", body)
		var apiIssue issueConfidentialAPI
		require.NoError(t, json.Unmarshal(body, &apiIssue))
		assert.False(t, apiIssue.Confidential)

		// Exactly one confidentiality event comment was recorded, and the lift
		// produced one action fan-out event for its audience.
		issue, err := database.Handle.Issues().GetByIndex(t.Context(), s.repo.ID, s.secretIndex)
		require.NoError(t, err)

		var eventComments int64
		require.NoError(t, gormDB.Model(&database.Comment{}).
			Where("issue_id = ? AND type = ?", issue.ID, database.CommentTypeConfidentiality).
			Count(&eventComments).Error)
		assert.Equal(t, int64(1), eventComments, "exactly one confidentiality event comment")

		var liftActions int64
		require.NoError(t, gormDB.Model(&database.Action{}).
			Where("op_type = ? AND content LIKE ?", database.ActionUnconfidentialIssue, fmt.Sprintf("%d|%%", s.secretIndex)).
			Count(&liftActions).Error)
		assert.Equal(t, int64(2), liftActions, "one fan-out to the actor and the watching reporter")

		// Repeating the lift is a conflict and must not publish another event.
		status, body = s.ownerWeb.do(http.MethodPost, makePublicPath, map[string]any{"confirm": true})
		assert.Equal(t, http.StatusConflict, status, "repeat lift: %s", body)
		var eventCommentsAgain int64
		require.NoError(t, gormDB.Model(&database.Comment{}).
			Where("issue_id = ? AND type = ?", issue.ID, database.CommentTypeConfidentiality).
			Count(&eventCommentsAgain).Error)
		assert.Equal(t, eventComments, eventCommentsAgain)
		var liftActionsAgain int64
		require.NoError(t, gormDB.Model(&database.Action{}).
			Where("op_type = ? AND content LIKE ?", database.ActionUnconfidentialIssue, fmt.Sprintf("%d|%%", s.secretIndex)).
			Count(&liftActionsAgain).Error)
		assert.Equal(t, liftActions, liftActionsAgain)
	})
}

func containsIndex(indexes []int64, index int64) bool {
	for _, i := range indexes {
		if i == index {
			return true
		}
	}
	return false
}
