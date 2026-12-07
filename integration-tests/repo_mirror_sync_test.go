package integrationtests

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gogs.io/gogs/internal/database"
)

// restartMainServer stops the main server under test and starts it again with
// the same binary and configuration, and waits until it serves again. The
// replacement is stopped like the original at the end of the test run.
func restartMainServer(t *testing.T) {
	t.Helper()

	stopCurrentMainServer()
	stop, err := startServer(serverBinary, serverConfigPath, serverURL, serverLogPath+".restart", serverSpansURL)
	require.NoError(t, err)
	stopCurrentMainServer = stop
}

// mirrorSettingsResponse is the mirror part of the repository settings
// response the web API sends.
type mirrorSettingsResponse struct {
	Address              string     `json:"address"`
	Interval             int        `json:"interval"`
	EnablePrune          bool       `json:"enablePrune"`
	LastSyncedAt         *time.Time `json:"lastSyncedAt"`
	ConsecutiveFailures  int        `json:"consecutiveFailures"`
	LastError            string     `json:"lastError"`
	LastSuccessfulSyncAt *time.Time `json:"lastSuccessfulSyncAt"`
	NextSyncAt           time.Time  `json:"nextSyncAt"`
}

func getMirrorSettings(t *testing.T, c *client, repo *Repository) mirrorSettingsResponse {
	t.Helper()

	var settings struct {
		Mirror *mirrorSettingsResponse `json:"mirror"`
	}
	c.doJSON(http.MethodGet, repoSettingsAPIPath(repo, "/settings"), nil, http.StatusOK, &settings)
	require.NotNil(t, settings.Mirror)
	return *settings.Mirror
}

// waitMirrorSyncResult waits until the mirror reaches the expected
// consecutive failure count. It does not rely on wall-clock changes of the
// sync time, because a sync queued before a restart can be processed by the
// restarted server before the test queues another one.
func waitMirrorSyncResult(t *testing.T, repo *Repository, wantFailures int) *database.Mirror {
	t.Helper()

	var stored *database.Mirror
	require.Eventually(t, func() bool {
		var err error
		stored, err = database.Handle.Mirrors().GetByRepoID(t.Context(), repo.ID)
		return err == nil && stored.ConsecutiveFailures == wantFailures
	}, 30*time.Second, 200*time.Millisecond, "mirror did not reach %d consecutive failures", wantFailures)
	return stored
}

// triggerMirrorSync queues a sync through the endpoint of the settings page.
// The UniqueQueue drops duplicates, so callers wait on the persisted status
// with waitMirrorSyncResult instead of assuming every request starts a new
// attempt.
func triggerMirrorSync(t *testing.T, c *client, repo *Repository) {
	t.Helper()

	status, body := c.do(http.MethodPost, repoSettingsAPIPath(repo, "/settings/mirror/sync"), repoSettingsNoBody)
	require.Equal(t, http.StatusAccepted, status, "response: %s", body)
}

// TestRepoMirrorSyncStatus drives a mirror through two failed syncs and one
// successful sync, and checks the persisted status, the backoff of the next
// scheduled sync and that a restart keeps both the schedule and the visible
// status.
func TestRepoMirrorSyncStatus(t *testing.T) {
	t.Parallel()

	owner := seedUser(t, CreateUserOptions{})
	source := seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true})
	c := authenticatedClient(t, owner)
	mirror, goodAddr := repoSettingsMigrate(t, c, owner, source, true)

	// Point the mirror at an address that cannot answer, without touching the
	// blocklist. A port on the loopback interface that nothing listens on fails
	// the accessibility check fast and deterministically.
	badAddr := "http://127.0.0.1:1/upstream/missing.git"
	status, body := c.do(http.MethodPut, repoSettingsAPIPath(mirror, "/settings/mirror"), map[string]any{
		"address":     badAddr,
		"interval":    1,
		"enablePrune": true,
	})
	require.Equal(t, http.StatusNoContent, status, "response: %s", body)

	mirrors := database.Handle.Mirrors()
	stored, err := mirrors.GetByRepoID(t.Context(), mirror.ID)
	require.NoError(t, err)
	require.Equal(t, 1, stored.Interval)

	// First failure: below the threshold, the next sync stays one interval away.
	triggerMirrorSync(t, c, mirror)
	stored = waitMirrorSyncResult(t, mirror, 1)
	firstFailureAt := stored.LastSyncUnix
	assert.Equal(t, string(database.MirrorSyncErrorUnreachable), stored.LastError)
	assert.Equal(t, int64(0), stored.LastSuccessfulSyncUnix)
	assert.Greater(t, stored.LastSyncUnix, int64(0))
	assert.Equal(t, int64(3600), stored.NextSyncUnix-firstFailureAt, "first failure keeps the one-hour interval")

	// Second failure: the threshold is reached, so the wait doubles to two
	// hours. The error category stays public and no credentials or addresses
	// are stored.
	triggerMirrorSync(t, c, mirror)
	stored = waitMirrorSyncResult(t, mirror, 2)
	secondFailureNextSync := stored.NextSyncUnix
	assert.Equal(t, string(database.MirrorSyncErrorUnreachable), stored.LastError)
	assert.NotContains(t, stored.LastError, "127.0.0.1")
	assert.NotContains(t, stored.LastError, badAddr)
	assert.Equal(t, int64(7200), secondFailureNextSync-stored.LastSyncUnix, "second failure backs off to two hours")

	// The settings response exposes the same status to an admin, without the
	// raw error or the source address beyond the editable address field.
	visible := getMirrorSettings(t, c, mirror)
	assert.Equal(t, 2, visible.ConsecutiveFailures)
	assert.Equal(t, string(database.MirrorSyncErrorUnreachable), visible.LastError)
	assert.Nil(t, visible.LastSuccessfulSyncAt)
	assert.Equal(t, time.Unix(secondFailureNextSync, 0).Unix(), visible.NextSyncAt.Unix())

	// A restart keeps the schedule and the visible status, since both are
	// persisted rather than kept in memory.
	restartMainServer(t)
	stored, err = mirrors.GetByRepoID(t.Context(), mirror.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, stored.ConsecutiveFailures)
	assert.Equal(t, string(database.MirrorSyncErrorUnreachable), stored.LastError)
	assert.Equal(t, secondFailureNextSync, stored.NextSyncUnix)
	visible = getMirrorSettings(t, c, mirror)
	assert.Equal(t, 2, visible.ConsecutiveFailures)
	assert.Equal(t, string(database.MirrorSyncErrorUnreachable), visible.LastError)
	assert.Equal(t, time.Unix(secondFailureNextSync, 0).Unix(), visible.NextSyncAt.Unix())

	// The backoff only affects automatic syncs. A manual retry runs at once,
	// even while the next automatic sync is far away.
	status, body = c.do(http.MethodPut, repoSettingsAPIPath(mirror, "/settings/mirror"), map[string]any{
		"address":     goodAddr,
		"interval":    1,
		"enablePrune": true,
	})
	require.Equal(t, http.StatusNoContent, status, "response: %s", body)
	lastSuccessfulSyncBefore := stored.LastSuccessfulSyncUnix
	triggerMirrorSync(t, c, mirror)
	stored = waitMirrorSyncResult(t, mirror, 0)
	assert.Empty(t, stored.LastError, "error category is cleared")
	assert.Greater(t, stored.LastSuccessfulSyncUnix, lastSuccessfulSyncBefore)
	assert.Equal(t, stored.LastSyncUnix, stored.LastSuccessfulSyncUnix)
	assert.Greater(t, stored.NextSyncUnix, time.Now().Unix(), "next sync is scheduled in the future")

	// A failure after a success starts counting from zero again.
	status, body = c.do(http.MethodPut, repoSettingsAPIPath(mirror, "/settings/mirror"), map[string]any{
		"address":     badAddr,
		"interval":    1,
		"enablePrune": true,
	})
	require.Equal(t, http.StatusNoContent, status, "response: %s", body)
	triggerMirrorSync(t, c, mirror)
	stored = waitMirrorSyncResult(t, mirror, 1)
	assert.Equal(t, string(database.MirrorSyncErrorUnreachable), stored.LastError)
}

// TestRepoMirrorDeleteStopsSync checks that deleting a mirror removes its
// mirror row, so a queued or scheduled sync can neither run nor come back.
// The queue itself lives in the server process, so the observable contract is
// that the row is gone and no failure status gets written after the deletion.
func TestRepoMirrorDeleteStopsSync(t *testing.T) {
	t.Parallel()

	owner := seedUser(t, CreateUserOptions{})
	source := seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true})
	c := authenticatedClient(t, owner)
	mirror, _ := repoSettingsMigrate(t, c, owner, source, true)

	// Give the mirror a recorded failure, so any sync after the deletion would
	// have to touch the row and could be detected.
	badAddr := "http://127.0.0.1:1/upstream/missing.git"
	status, body := c.do(http.MethodPut, repoSettingsAPIPath(mirror, "/settings/mirror"), map[string]any{
		"address":     badAddr,
		"interval":    1,
		"enablePrune": true,
	})
	require.Equal(t, http.StatusNoContent, status, "response: %s", body)
	triggerMirrorSync(t, c, mirror)
	waitMirrorSyncResult(t, mirror, 1)

	// Convert the mirror to a regular repository, which deletes the mirror row
	// and purges its queue entry in the server process.
	status, body = c.do(http.MethodPost, repoSettingsAPIPath(mirror, "/settings/convert"), map[string]any{"repoName": mirror.Name})
	require.Equal(t, http.StatusNoContent, status, "response: %s", body)
	_, err := database.Handle.Mirrors().GetByRepoID(t.Context(), mirror.ID)
	assert.True(t, database.IsMirrorNotExist(err), "mirror row left behind: %v", err)

	// The sync endpoint no longer exists for the regular repository.
	status, body = c.do(http.MethodPost, repoSettingsAPIPath(mirror, "/settings/mirror/sync"), repoSettingsNoBody)
	assert.Equal(t, http.StatusNotFound, status, "response: %s", body)
}
