package integrationtests

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gogs.io/gogs/internal/database"
)

// branchFilterDelivery is one request a fake webhook receiver recorded.
type branchFilterDelivery struct {
	Header http.Header
	Body   []byte
}

// branchFilterCollector is a fake webhook endpoint that records every request
// it receives, preserving arrival order.
type branchFilterCollector struct {
	mu         sync.Mutex
	deliveries []branchFilterDelivery
}

func (c *branchFilterCollector) add(d branchFilterDelivery) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deliveries = append(c.deliveries, d)
}

func (c *branchFilterCollector) snapshot() []branchFilterDelivery {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]branchFilterDelivery, len(c.deliveries))
	copy(out, c.deliveries)
	return out
}

// branchFilterReceiver starts a fake receiver that answers 200 and records
// the request headers and body.
func branchFilterReceiver(t *testing.T) (string, *branchFilterCollector) {
	t.Helper()

	collector := &branchFilterCollector{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		collector.add(branchFilterDelivery{Header: r.Header.Clone(), Body: body})
		_, _ = w.Write([]byte("received"))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/hook", collector
}

// branchFilterCreateHook creates a choose-events Gogs webhook with the given
// branch filter and returns its ID. A nil filter omits the field.
func branchFilterCreateHook(t *testing.T, c *client, repo *Repository, url, secret string, events map[string]bool, filter []string) int64 {
	t.Helper()

	body := map[string]any{
		"type":         "gogs",
		"url":          url,
		"contentType":  "json",
		"secret":       secret,
		"events":       "choose_events",
		"chosenEvents": events,
		"active":       true,
	}
	if filter != nil {
		body["branchFilter"] = filter
	}
	var created struct {
		ID int64 `json:"id"`
	}
	c.doJSON(http.MethodPost, repoSettingsAPIPath(repo, "/settings/hooks"), body, http.StatusCreated, &created)
	require.NotZero(t, created.ID)
	return created.ID
}

// branchFilterEvent is the subset of a delivery used to check event selection.
type branchFilterEvent struct {
	Event   string
	Ref     string
	RefType string
	After   string
}

func branchFilterParseEvent(t *testing.T, d branchFilterDelivery) branchFilterEvent {
	t.Helper()

	var payload struct {
		Ref     string `json:"ref"`
		RefType string `json:"ref_type"`
		After   string `json:"after"`
	}
	require.NoError(t, json.Unmarshal(d.Body, &payload), "payload: %s", d.Body)
	return branchFilterEvent{
		Event:   d.Header.Get("X-Gogs-Event"),
		Ref:     payload.Ref,
		RefType: payload.RefType,
		After:   payload.After,
	}
}

// branchFilterWaitTasks waits until the webhook has exactly want deliveries
// and every one has been attempted.
func branchFilterWaitTasks(t *testing.T, hookID, want int64) {
	t.Helper()

	require.Eventually(t, func() bool {
		tasks, err := database.Handle.HookTasks().ListByWebhook(t.Context(), hookID, 1, 0)
		if err != nil || int64(len(tasks)) != want {
			return false
		}
		for _, task := range tasks {
			if !task.IsDelivered || task.Delivered == 0 {
				return false
			}
		}
		return true
	}, 30*time.Second, 200*time.Millisecond, "hook %d did not reach %d delivered tasks", hookID, want)
}

// branchFilterAssertSignatures verifies every recorded request carries the
// HMAC-SHA256 signature of its raw body with the hook secret and that the
// header values match the stored delivery records.
func branchFilterAssertSignatures(t *testing.T, hookID int64, secret string, deliveries []branchFilterDelivery) {
	t.Helper()

	for _, d := range deliveries {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(d.Body)
		assert.Equal(t, hex.EncodeToString(mac.Sum(nil)), d.Header.Get("X-Gogs-Signature"), "signature header")
		assert.Equal(t, d.Header.Get("X-Gogs-Event"), d.Header.Get("X-Github-Event"), "GitHub-compatible event header")

		uuid := d.Header.Get("X-Gogs-Delivery")
		require.NotEmpty(t, uuid)
		task, err := database.Handle.HookTasks().GetByUUID(t.Context(), hookID, uuid)
		require.NoError(t, err)
		assert.Equal(t, task.Signature, d.Header.Get("X-Gogs-Signature"), "stored signature")
		assert.Equal(t, task.PayloadContent, string(d.Body), "stored payload")
		assert.Equal(t, string(task.EventType), d.Header.Get("X-Gogs-Event"), "stored event")
	}
}

// TestRepoSettingsWebhookBranchFilter drives real pushes of main, release/v1
// and release/v2 against a webhook filtered to release/* and checks the number
// of delivery records, the request signatures and the original event
// selection with a fake receiver that records the request headers.
func TestRepoSettingsWebhookBranchFilter(t *testing.T) {
	t.Parallel()

	owner := seedUser(t, CreateUserOptions{})
	repo := seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true})
	defaultBranch := repoSettingsDefaultBranch(t, repo)
	require.Equal(t, "main", defaultBranch)
	c := authenticatedClient(t, owner)
	hooksPath := repoSettingsAPIPath(repo, "/settings/hooks")
	hookPath := func(id int64) string { return hooksPath + "/" + strconv.FormatInt(id, 10) }

	filteredURL, filtered := branchFilterReceiver(t)
	allURL, all := branchFilterReceiver(t)
	pushOnlyURL, pushOnly := branchFilterReceiver(t)
	issuesURL, issues := branchFilterReceiver(t)

	eventsCDP := map[string]bool{"push": true, "create": true, "delete": true}
	filterID := branchFilterCreateHook(t, c, repo, filteredURL, "filter-secret", eventsCDP, []string{"release/*"})
	allID := branchFilterCreateHook(t, c, repo, allURL, "all-secret", eventsCDP, nil)
	pushOnlyID := branchFilterCreateHook(t, c, repo, pushOnlyURL, "push-secret", map[string]bool{"push": true}, []string{"refs/heads/release/*"})
	issuesID := branchFilterCreateHook(t, c, repo, issuesURL, "issues-secret", map[string]bool{"issues": true}, []string{"release/*"})

	// The configured shorthand pattern is stored and returned as the canonical
	// full-ref glob, and the API rejects patterns it cannot validate.
	var settingsResp struct {
		Settings struct {
			BranchFilter []string `json:"branchFilter"`
		} `json:"settings"`
	}
	status, body := c.do(http.MethodGet, hookPath(filterID), nil)
	require.Equal(t, http.StatusOK, status, "response: %s", body)
	require.NoError(t, json.Unmarshal(body, &settingsResp))
	assert.Equal(t, []string{"refs/heads/release/*"}, settingsResp.Settings.BranchFilter)

	// An unfiltered hook reports an empty array rather than null.
	status, body = c.do(http.MethodGet, hookPath(allID), nil)
	require.Equal(t, http.StatusOK, status, "response: %s", body)
	var unfilteredResp struct {
		Settings struct {
			BranchFilter []string `json:"branchFilter"`
		} `json:"settings"`
	}
	require.NoError(t, json.Unmarshal(body, &unfilteredResp))
	assert.Empty(t, unfilteredResp.Settings.BranchFilter)

	for _, tc := range []struct {
		name   string
		filter []string
	}{
		{name: "tag pattern", filter: []string{"refs/tags/v1.*"}},
		{name: "bad character", filter: []string{"release /v1"}},
		{name: "too many", filter: repeatBranchFilterPatterns("release/*", 33)},
	} {
		t.Run("invalid "+tc.name, func(t *testing.T) {
			status, body := c.do(http.MethodPost, hooksPath, map[string]any{
				"type":         "gogs",
				"url":          filteredURL,
				"contentType":  "json",
				"events":       "choose_events",
				"chosenEvents": eventsCDP,
				"branchFilter": tc.filter,
				"active":       true,
			})
			assert.Equal(t, http.StatusBadRequest, status, "response: %s", body)
			assert.NotEmpty(t, repoSettingsFieldError(t, body, "branchFilter"))
		})
	}

	// Drive the repository over HTTP with real Git pushes.
	remote := gitTransports(t, owner, repo)["http"]
	dir := filepath.Join(t.TempDir(), "clone")
	out, err := remote.git(filepath.Dir(dir), "clone", remote.url, dir)
	require.NoError(t, err, "clone: %s", out)
	push := func(refspecs ...string) {
		t.Helper()
		out, err := remote.git(dir, append([]string{"push", "origin"}, refspecs...)...)
		require.NoError(t, err, "push %v: %s", refspecs, out)
	}
	commitFile := func(name string) string { return gitCommitFile(t, dir, name) }
	checkout := func(args ...string) { gitRun(t, dir, append([]string{"checkout"}, args...)...) }

	// A push to main is outside the filter.
	mainSHA1 := commitFile(UniqueName("main-") + ".txt")
	push("main")

	// New branch release/v1: create then push.
	checkout("-b", "release/v1")
	v1SHA1 := commitFile(UniqueName("rel-v1-") + ".txt")
	push("release/v1")

	// A second main push stays filtered out.
	checkout("main")
	mainSHA2 := commitFile(UniqueName("main-") + ".txt")
	push("main")

	// An update to release/v1 matches.
	checkout("release/v1")
	v1SHA2 := commitFile(UniqueName("rel-v1-") + ".txt")
	push("release/v1")

	// New branch release/v2 from main: create then push, followed by an update.
	checkout("-b", "release/v2", "main")
	v2SHA1 := commitFile(UniqueName("rel-v2-") + ".txt")
	push("release/v2")
	v2SHA2 := commitFile(UniqueName("rel-v2-") + ".txt")
	push("release/v2")

	// A non-matching branch is created and later deleted; neither event is
	// recorded for the filtered hook.
	checkout("-b", "feature/ignored", "main")
	featureSHA := commitFile(UniqueName("feat-") + ".txt")
	push("feature/ignored")

	// Deletes are pushed one ref at a time to keep the server event order
	// deterministic.
	push(":release/v1")
	push(":release/v2")
	push(":feature/ignored")

	// An issue event has no branch ref and keeps the old behavior even though
	// the hook configures a branch filter.
	issueCreate(t, c, repo, UniqueName("Issue "), "Body")

	// Task counts are the authoritative record of which events produced
	// deliveries.
	branchFilterWaitTasks(t, filterID, 8)
	branchFilterWaitTasks(t, allID, 13)
	branchFilterWaitTasks(t, pushOnlyID, 4)
	branchFilterWaitTasks(t, issuesID, 1)

	filteredDeliveries := filtered.snapshot()
	allDeliveries := all.snapshot()
	pushOnlyDeliveries := pushOnly.snapshot()
	issuesDeliveries := issues.snapshot()
	require.Len(t, filteredDeliveries, 8)
	require.Len(t, allDeliveries, 13)
	require.Len(t, pushOnlyDeliveries, 4)
	require.Len(t, issuesDeliveries, 1)

	// The filtered hook receives exactly the eight matching events in server
	// event order: branch create precedes the push of the same new branch.
	wantFiltered := []branchFilterEvent{
		{Event: "create", Ref: "release/v1", RefType: "branch"},
		{Event: "push", Ref: "refs/heads/release/v1", After: v1SHA1},
		{Event: "push", Ref: "refs/heads/release/v1", After: v1SHA2},
		{Event: "create", Ref: "release/v2", RefType: "branch"},
		{Event: "push", Ref: "refs/heads/release/v2", After: v2SHA1},
		{Event: "push", Ref: "refs/heads/release/v2", After: v2SHA2},
		{Event: "delete", Ref: "release/v1", RefType: "branch"},
		{Event: "delete", Ref: "release/v2", RefType: "branch"},
	}
	gotFiltered := make([]branchFilterEvent, 0, len(filteredDeliveries))
	for _, d := range filteredDeliveries {
		gotFiltered = append(gotFiltered, branchFilterParseEvent(t, d))
	}
	assert.Equal(t, wantFiltered, gotFiltered)

	// The unfiltered control hook receives every event, including main and
	// the ignored feature branch and the tag-free delete sequence.
	wantAll := []branchFilterEvent{
		{Event: "push", Ref: "refs/heads/main", After: mainSHA1},
		{Event: "create", Ref: "release/v1", RefType: "branch"},
		{Event: "push", Ref: "refs/heads/release/v1", After: v1SHA1},
		{Event: "push", Ref: "refs/heads/main", After: mainSHA2},
		{Event: "push", Ref: "refs/heads/release/v1", After: v1SHA2},
		{Event: "create", Ref: "release/v2", RefType: "branch"},
		{Event: "push", Ref: "refs/heads/release/v2", After: v2SHA1},
		{Event: "push", Ref: "refs/heads/release/v2", After: v2SHA2},
		{Event: "create", Ref: "feature/ignored", RefType: "branch"},
		{Event: "push", Ref: "refs/heads/feature/ignored", After: featureSHA},
		{Event: "delete", Ref: "release/v1", RefType: "branch"},
		{Event: "delete", Ref: "release/v2", RefType: "branch"},
		{Event: "delete", Ref: "feature/ignored", RefType: "branch"},
	}
	gotAll := make([]branchFilterEvent, 0, len(allDeliveries))
	for _, d := range allDeliveries {
		gotAll = append(gotAll, branchFilterParseEvent(t, d))
	}
	assert.Equal(t, wantAll, gotAll)

	// The push-only filtered hook honors the original event selection: only
	// the four matching push events, no create or delete.
	wantPushOnly := []branchFilterEvent{
		{Event: "push", Ref: "refs/heads/release/v1", After: v1SHA1},
		{Event: "push", Ref: "refs/heads/release/v1", After: v1SHA2},
		{Event: "push", Ref: "refs/heads/release/v2", After: v2SHA1},
		{Event: "push", Ref: "refs/heads/release/v2", After: v2SHA2},
	}
	gotPushOnly := make([]branchFilterEvent, 0, len(pushOnlyDeliveries))
	for _, d := range pushOnlyDeliveries {
		gotPushOnly = append(gotPushOnly, branchFilterParseEvent(t, d))
	}
	assert.Equal(t, wantPushOnly, gotPushOnly)

	// The issues hook still receives its event despite the branch filter.
	assert.Equal(t, "issues", issuesDeliveries[0].Header.Get("X-Gogs-Event"))
	var issuePayload struct {
		Action string `json:"action"`
		Number int64  `json:"number"`
	}
	require.NoError(t, json.Unmarshal(issuesDeliveries[0].Body, &issuePayload))
	assert.Equal(t, "opened", issuePayload.Action)
	assert.Positive(t, issuePayload.Number)

	// Every recorded request has a valid signature for its hook secret and
	// headers that match the stored delivery record.
	branchFilterAssertSignatures(t, filterID, "filter-secret", filteredDeliveries)
	branchFilterAssertSignatures(t, allID, "all-secret", allDeliveries)
	branchFilterAssertSignatures(t, pushOnlyID, "push-secret", pushOnlyDeliveries)
	branchFilterAssertSignatures(t, issuesID, "issues-secret", issuesDeliveries)

	// The filtered receiver never saw a main or feature ref.
	for _, d := range filteredDeliveries {
		assert.NotContains(t, string(d.Body), `"ref": "refs/heads/main"`)
		assert.NotContains(t, string(d.Body), `"ref": "refs/heads/feature/ignored"`)
	}

	// The v1 REST API accepts the same filter through its config map and
	// reports it on the hook.
	api := apiV1Client(t, owner)
	var apiHook struct {
		ID           int64             `json:"id"`
		BranchFilter []string          `json:"branch_filter"`
		Config       map[string]string `json:"config"`
	}
	api.doJSON(http.MethodPost, apiV1RepoPath(repo, "/hooks"), map[string]any{
		"type":   "gogs",
		"config": map[string]string{"url": filteredURL, "content_type": "json", "secret": "v1-secret", "branch_filter": "release/*"},
		"events": []string{"push", "create", "delete"},
		"active": true,
	}, http.StatusCreated, &apiHook)
	assert.Equal(t, []string{"refs/heads/release/*"}, apiHook.BranchFilter)
	assert.Equal(t, "refs/heads/release/*", apiHook.Config["branch_filter"])

	status, body = api.do(http.MethodPost, apiV1RepoPath(repo, "/hooks"), map[string]any{
		"type":   "gogs",
		"config": map[string]string{"url": filteredURL, "content_type": "json", "branch_filter": "refs/tags/*"},
		"events": []string{"push"},
		"active": true,
	})
	assert.Equal(t, http.StatusUnprocessableEntity, status, "response: %s", body)
}

// TestRepoSettingsWebhookBranchFilterUpdate proves a configuration update
// applies to events prepared afterwards while deliveries already queued are
// governed by their stored snapshots (covered at the store level).
func TestRepoSettingsWebhookBranchFilterUpdate(t *testing.T) {
	t.Parallel()

	owner := seedUser(t, CreateUserOptions{})
	repo := seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true})
	c := authenticatedClient(t, owner)
	hookPath := repoSettingsAPIPath(repo, "/settings/hooks") + "/"

	filteredURL, filtered := branchFilterReceiver(t)
	controlURL, control := branchFilterReceiver(t)
	eventsCDP := map[string]bool{"push": true, "create": true, "delete": true}
	filterID := branchFilterCreateHook(t, c, repo, filteredURL, "update-secret", eventsCDP, []string{"release/*"})
	controlID := branchFilterCreateHook(t, c, repo, controlURL, "control-secret", eventsCDP, nil)

	remote := gitTransports(t, owner, repo)["http"]
	dir := filepath.Join(t.TempDir(), "clone")
	out, err := remote.git(filepath.Dir(dir), "clone", remote.url, dir)
	require.NoError(t, err, "clone: %s", out)
	push := func(refspecs ...string) {
		t.Helper()
		out, err := remote.git(dir, append([]string{"push", "origin"}, refspecs...)...)
		require.NoError(t, err, "push %v: %s", refspecs, out)
	}

	// First event matches the release filter.
	gitRun(t, dir, "checkout", "-b", "release/v1")
	v1SHA := gitCommitFile(t, dir, UniqueName("rel-")+".txt")
	push("release/v1")
	branchFilterWaitTasks(t, filterID, 2)
	branchFilterWaitTasks(t, controlID, 2)

	// Change the filter to main only. The PATCH replaces the settings and the
	// next Prepare reads the updated row.
	status, body := c.do(http.MethodPatch, hookPath+strconv.FormatInt(filterID, 10), map[string]any{
		"url":          filteredURL,
		"contentType":  "json",
		"secret":       "update-secret",
		"events":       "choose_events",
		"chosenEvents": eventsCDP,
		"branchFilter": []string{"main"},
		"active":       true,
	})
	require.Equal(t, http.StatusNoContent, status, "response: %s", body)

	var settingsResp struct {
		Settings struct {
			BranchFilter []string `json:"branchFilter"`
		} `json:"settings"`
	}
	status, body = c.do(http.MethodGet, hookPath+strconv.FormatInt(filterID, 10), nil)
	require.Equal(t, http.StatusOK, status, "response: %s", body)
	require.NoError(t, json.Unmarshal(body, &settingsResp))
	assert.Equal(t, []string{"refs/heads/main"}, settingsResp.Settings.BranchFilter)

	// A main push now matches the new rule.
	gitRun(t, dir, "checkout", "main")
	mainSHA := gitCommitFile(t, dir, UniqueName("main-")+".txt")
	push("main")
	branchFilterWaitTasks(t, filterID, 3)
	branchFilterWaitTasks(t, controlID, 3)

	// An update to release/v1 is processed by the same push path; the
	// unfiltered control reaches four tasks once the push is processed. The
	// filtered hook is evaluated in the same prepare loop before the control
	// task is created, so its count stays at three.
	gitRun(t, dir, "checkout", "release/v1")
	gitCommitFile(t, dir, UniqueName("rel-")+".txt")
	push("release/v1")
	branchFilterWaitTasks(t, controlID, 4)
	filteredTasks, err := database.Handle.HookTasks().ListByWebhook(t.Context(), filterID, 1, 0)
	require.NoError(t, err)
	assert.Len(t, filteredTasks, 3, "the updated filter rejects the release/v1 update")

	filteredDeliveries := filtered.snapshot()
	require.Len(t, filteredDeliveries, 3)
	got := make([]branchFilterEvent, 0, len(filteredDeliveries))
	for _, d := range filteredDeliveries {
		got = append(got, branchFilterParseEvent(t, d))
	}
	assert.Equal(t, []branchFilterEvent{
		{Event: "create", Ref: "release/v1", RefType: "branch"},
		{Event: "push", Ref: "refs/heads/release/v1", After: v1SHA},
		{Event: "push", Ref: "refs/heads/main", After: mainSHA},
	}, got)
	branchFilterAssertSignatures(t, filterID, "update-secret", filteredDeliveries)

	// The control hook saw the release/v1 update as its fourth delivery.
	controlDeliveries := control.snapshot()
	require.Len(t, controlDeliveries, 4)
	assert.Equal(t, "push", controlDeliveries[3].Header.Get("X-Gogs-Event"))
	var lastPayload struct {
		Ref string `json:"ref"`
	}
	require.NoError(t, json.Unmarshal(controlDeliveries[3].Body, &lastPayload))
	assert.Equal(t, "refs/heads/release/v1", lastPayload.Ref)
}

func repeatBranchFilterPatterns(pattern string, n int) []string {
	patterns := make([]string, 0, n)
	for range n {
		patterns = append(patterns, pattern)
	}
	return patterns
}
