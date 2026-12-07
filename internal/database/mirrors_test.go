package database

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"unknwon.dev/x/logx"
)

func TestMirrors(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	t.Parallel()

	ctx := context.Background()
	s := &MirrorsStore{
		db: newTestDB(t, "MirrorsStore"),
	}

	for _, tc := range []struct {
		name string
		test func(t *testing.T, ctx context.Context, s *MirrorsStore)
	}{
		{"GetByRepoID", mirrorsGetByRepoID},
		{"LoadForRepos", mirrorsLoadForRepos},
		{"Update", mirrorsUpdate},
		{"DeleteByRepoID", mirrorsDeleteByRepoID},
		{"listDueRepoIDs", mirrorsListDueRepoIDs},
		{"recordSyncFailure", mirrorsRecordSyncFailure},
		{"recordSyncSuccess", mirrorsRecordSyncSuccess},
		{"DeleteByRepoIDPurgesQueue", mirrorsDeleteByRepoIDPurgesQueue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() {
				err := clearTables(t, s.db)
				require.NoError(t, err)
			})
			tc.test(t, ctx, s)
		})
		if t.Failed() {
			break
		}
	}
}

// newTestMirror creates a mirror repository of a new user, and its mirror that
// syncs every given hours and is next due at given time.
func newTestMirror(t *testing.T, ctx context.Context, s *MirrorsStore, name string, interval int, nextSync time.Time) *Mirror {
	t.Helper()

	owner, err := newUsersStore(s.db).Create(ctx, "mirror-"+name, "mirror-"+name+"@example.com", CreateUserOptions{})
	require.NoError(t, err)
	repo, err := newReposStore(s.db).Create(ctx, owner.ID, CreateRepoOptions{Name: name, Mirror: true})
	require.NoError(t, err)
	m := &Mirror{RepoID: repo.ID, Interval: interval, EnablePrune: true, NextSync: nextSync}
	err = s.db.Create(m).Error
	require.NoError(t, err)
	return m
}

func mirrorsGetByRepoID(t *testing.T, ctx context.Context, s *MirrorsStore) {
	nextSync := time.Unix(1_800_000_000, 0)
	m := newTestMirror(t, ctx, s, "repo1", 8, nextSync)

	got, err := s.GetByRepoID(ctx, m.RepoID)
	require.NoError(t, err)
	assert.Equal(t, m.ID, got.ID)
	assert.Equal(t, 8, got.Interval)
	assert.Equal(t, nextSync.Unix(), got.NextSync.Unix())
	require.NotNil(t, got.Repo)
	assert.Equal(t, m.RepoID, got.Repo.ID)
	require.NotNil(t, got.Repo.Owner)
	assert.Equal(t, "mirror-repo1", got.Repo.Owner.Name)

	_, err = s.GetByRepoID(ctx, 404)
	assert.True(t, IsMirrorNotExist(err), "got %v", err)
}

func mirrorsLoadForRepos(t *testing.T, ctx context.Context, s *MirrorsStore) {
	m1 := newTestMirror(t, ctx, s, "repo1", 8, time.Now())
	m2 := newTestMirror(t, ctx, s, "repo2", 24, time.Now())

	reposStore := newReposStore(s.db)
	repo1, err := reposStore.GetByID(ctx, m1.RepoID)
	require.NoError(t, err)
	repo2, err := reposStore.GetByID(ctx, m2.RepoID)
	require.NoError(t, err)
	// A mirror whose mirror settings are gone.
	repo3, err := reposStore.Create(ctx, repo1.OwnerID, CreateRepoOptions{Name: "repo3", Mirror: true})
	require.NoError(t, err)
	// A regular repository whose ID has a mirror is not looked up.
	regular := &Repository{ID: m2.RepoID}

	err = s.LoadForRepos(ctx, repo1, repo2, repo3, regular)
	require.NoError(t, err)
	require.NotNil(t, repo1.Mirror)
	assert.Equal(t, m1.ID, repo1.Mirror.ID)
	assert.Same(t, repo1, repo1.Repo)
	require.NotNil(t, repo2.Mirror)
	assert.Equal(t, 24, repo2.Interval)
	assert.Nil(t, repo3.Mirror)
	assert.Nil(t, regular.Mirror)
}

func mirrorsUpdate(t *testing.T, ctx context.Context, s *MirrorsStore) {
	m := newTestMirror(t, ctx, s, "repo1", 8, time.Now())
	got, err := s.GetByRepoID(ctx, m.RepoID)
	require.NoError(t, err)

	nextSync := time.Unix(1_900_000_000, 0)
	got.Interval = 48
	got.EnablePrune = false
	got.NextSync = nextSync
	err = s.Update(ctx, got)
	require.NoError(t, err)

	got, err = s.GetByRepoID(ctx, m.RepoID)
	require.NoError(t, err)
	assert.Equal(t, 48, got.Interval)
	assert.False(t, got.EnablePrune)
	assert.Equal(t, nextSync.Unix(), got.NextSyncUnix)
}

func mirrorsDeleteByRepoID(t *testing.T, ctx context.Context, s *MirrorsStore) {
	m1 := newTestMirror(t, ctx, s, "repo1", 8, time.Now())
	m2 := newTestMirror(t, ctx, s, "repo2", 8, time.Now())

	err := s.DeleteByRepoID(ctx, m1.RepoID)
	require.NoError(t, err)
	_, err = s.GetByRepoID(ctx, m1.RepoID)
	assert.True(t, IsMirrorNotExist(err), "got %v", err)
	_, err = s.GetByRepoID(ctx, m2.RepoID)
	require.NoError(t, err)

	// Deleting a mirror that does not exist is not an error.
	err = s.DeleteByRepoID(ctx, m1.RepoID)
	require.NoError(t, err)
}

func mirrorsListDueRepoIDs(t *testing.T, ctx context.Context, s *MirrorsStore) {
	now := time.Unix(1_800_000_000, 0)
	due := newTestMirror(t, ctx, s, "due", 8, now.Add(-time.Hour))
	dueNow := newTestMirror(t, ctx, s, "due-now", 8, now)
	newTestMirror(t, ctx, s, "later", 8, now.Add(time.Second))
	disconnected := newTestMirror(t, ctx, s, "disconnected", 8, now.Add(-time.Hour))
	err := s.db.Where("id = ?", disconnected.RepoID).Delete(new(Repository)).Error
	require.NoError(t, err)
	// More due mirrors than any supported database binds parameters in one
	// statement.
	const manyDue = 65_536
	many := make([]*Mirror, 0, manyDue)
	for i := range manyDue {
		many = append(many, &Mirror{RepoID: 1_000_000 + int64(i), Interval: 8, NextSync: now.Add(-time.Hour)})
	}
	err = s.db.CreateInBatches(many, 1000).Error
	require.NoError(t, err)

	got, err := s.listDueRepoIDs(ctx, logx.NewNoopLogger(), now)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int64{due.RepoID, dueNow.RepoID}, got)
}

func TestBackoffInterval(t *testing.T) {
	interval := time.Hour
	for _, tc := range []struct {
		failures int
		want     time.Duration
	}{
		{0, interval},
		{1, interval},
		// The threshold is reached, so the first backoff doubles the wait.
		{2, 2 * time.Hour},
		{3, 4 * time.Hour},
		{4, 8 * time.Hour},
		{5, 16 * time.Hour},
		{6, mirrorMaxBackoffInterval},
		{100, mirrorMaxBackoffInterval},
	} {
		assert.Equal(t, tc.want, backoffInterval(interval, tc.failures), "failures: %d", tc.failures)
	}
}

func mirrorsRecordSyncFailure(t *testing.T, ctx context.Context, s *MirrorsStore) {
	m := newTestMirror(t, ctx, s, "repo1", 1, time.Unix(1_800_000_000, 0))
	failedAt := time.Unix(1_800_000_300, 0)

	// The first failure stays on the regular interval, since the threshold of
	// two consecutive failures is not reached.
	err := s.recordSyncFailure(ctx, m.RepoID, MirrorSyncErrorUnreachable, failedAt)
	require.NoError(t, err)
	got, err := s.GetByRepoID(ctx, m.RepoID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ConsecutiveFailures)
	assert.Equal(t, string(MirrorSyncErrorUnreachable), got.LastError)
	assert.Equal(t, failedAt.Unix(), got.LastSyncUnix, "failed attempt time is recorded")
	assert.Equal(t, failedAt.Add(time.Hour).Unix(), got.NextSyncUnix)
	assert.Equal(t, int64(0), got.LastSuccessfulSyncUnix)

	// The second failure reaches the threshold, so it backs off to twice the
	// interval.
	err = s.recordSyncFailure(ctx, m.RepoID, MirrorSyncErrorUnreachable, failedAt)
	require.NoError(t, err)
	got, err = s.GetByRepoID(ctx, m.RepoID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.ConsecutiveFailures)
	assert.Equal(t, failedAt.Add(2*time.Hour).Unix(), got.NextSyncUnix)

	// Every further failure doubles the wait again.
	err = s.recordSyncFailure(ctx, m.RepoID, MirrorSyncErrorAuth, failedAt)
	require.NoError(t, err)
	got, err = s.GetByRepoID(ctx, m.RepoID)
	require.NoError(t, err)
	assert.Equal(t, 3, got.ConsecutiveFailures)
	assert.Equal(t, string(MirrorSyncErrorAuth), got.LastError)
	assert.Equal(t, failedAt.Add(4*time.Hour).Unix(), got.NextSyncUnix)

	// Another mirror is untouched.
	other := newTestMirror(t, ctx, s, "repo2", 1, time.Unix(1_800_000_000, 0))
	gotOther, err := s.GetByRepoID(ctx, other.RepoID)
	require.NoError(t, err)
	assert.Equal(t, 0, gotOther.ConsecutiveFailures)
	assert.Empty(t, gotOther.LastError)
}

func mirrorsRecordSyncSuccess(t *testing.T, ctx context.Context, s *MirrorsStore) {
	m := newTestMirror(t, ctx, s, "repo1", 2, time.Unix(1_800_000_000, 0))
	failedAt := time.Unix(1_800_000_300, 0)
	require.NoError(t, s.recordSyncFailure(ctx, m.RepoID, MirrorSyncErrorUnreachable, failedAt))
	require.NoError(t, s.recordSyncFailure(ctx, m.RepoID, MirrorSyncErrorUnreachable, failedAt))

	syncedAt := time.Unix(1_800_000_600, 0)
	err := s.recordSyncSuccess(ctx, m.RepoID, syncedAt)
	require.NoError(t, err)

	got, err := s.GetByRepoID(ctx, m.RepoID)
	require.NoError(t, err)
	assert.Equal(t, 0, got.ConsecutiveFailures, "failures are reset")
	assert.Empty(t, got.LastError, "error category is cleared")
	assert.Equal(t, syncedAt.Unix(), got.LastSuccessfulSyncUnix)
	assert.Equal(t, syncedAt.Unix(), got.LastSyncUnix)
	assert.Equal(t, syncedAt.Add(2*time.Hour).Unix(), got.NextSyncUnix)

	// The next failure starts counting from zero again, so no backoff.
	err = s.recordSyncFailure(ctx, m.RepoID, MirrorSyncErrorFailed, failedAt)
	require.NoError(t, err)
	got, err = s.GetByRepoID(ctx, m.RepoID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ConsecutiveFailures)
	assert.Equal(t, failedAt.Add(2*time.Hour).Unix(), got.NextSyncUnix)

	// Times past 2038 and long intervals do not fit in 32 bits, so the next
	// sync time is computed in Go.
	got.Interval = 1_000_000
	require.NoError(t, s.Update(ctx, got))
	later := time.Unix(2_200_000_000, 0)
	require.NoError(t, s.recordSyncSuccess(ctx, m.RepoID, later))
	got, err = s.GetByRepoID(ctx, m.RepoID)
	require.NoError(t, err)
	assert.Equal(t, later.Unix()+1_000_000*60*60, got.NextSyncUnix)
}

func mirrorsDeleteByRepoIDPurgesQueue(t *testing.T, ctx context.Context, s *MirrorsStore) {
	m1 := newTestMirror(t, ctx, s, "repo1", 8, time.Now())
	m2 := newTestMirror(t, ctx, s, "repo2", 8, time.Now())
	MirrorQueue.Add(m1.RepoID)
	MirrorQueue.Add(m2.RepoID)
	require.Equal(t, 2, MirrorQueue.Len())

	err := s.DeleteByRepoID(ctx, m1.RepoID)
	require.NoError(t, err)
	assert.Equal(t, 1, MirrorQueue.Len())
	assert.False(t, MirrorQueue.Exist(m1.RepoID), "deleted mirror is no longer queued")
	assert.True(t, MirrorQueue.Exist(m2.RepoID), "other mirrors stay queued")

	// Drain the remaining entry so it does not leak into other tests.
	queued := <-MirrorQueue.Queue()
	MirrorQueue.Remove(queued)
	assert.Equal(t, strconv.FormatInt(m2.RepoID, 10), queued)
}

func TestClassifyMirrorSyncError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want MirrorSyncError
	}{
		{"authentication failed", errors.New("fatal: Authentication failed for 'https://example.com/repo.git'"), MirrorSyncErrorAuth},
		{"http 403", errors.New("remote: 403 Forbidden"), MirrorSyncErrorAuth},
		{"could not read username", errors.New("fatal: could not read Username for 'https://example.com': terminal prompts disabled"), MirrorSyncErrorAuth},
		{"not found", errors.New("fatal: repository 'https://example.com/missing.git' not found"), MirrorSyncErrorNotFound},
		{"http 404", errors.New("remote: 404"), MirrorSyncErrorNotFound},
		{"does not exist", errors.New("fatal: remote error: Repository does not exist"), MirrorSyncErrorNotFound},
		{"other failure", errors.New("fatal: early EOF"), MirrorSyncErrorFailed},
		{"empty message", errors.New(""), MirrorSyncErrorFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, classifyMirrorSyncError(tc.err))
		})
	}
}

func TestParseRemoteUpdateOutput(t *testing.T) {
	tests := []struct {
		output     string
		expResults []*mirrorSyncResult
	}{
		{
			`
From https://try.gogs.io/unknwon/upsteam
 * [new branch]      develop    -> develop
   b0bb24f..1d85a4f  master     -> master
 - [deleted]         (none)     -> bugfix
`,
			[]*mirrorSyncResult{
				{"develop", gitShortEmptyID, ""},
				{"master", "b0bb24f", "1d85a4f"},
				{"bugfix", "", gitShortEmptyID},
			},
		},
	}
	for _, test := range tests {
		t.Run("", func(t *testing.T) {
			assert.Equal(t, test.expResults, parseRemoteUpdateOutput(logx.NewNoopLogger(), test.output))
		})
	}
}

func TestMirrorGitEnv(t *testing.T) {
	gitConfigGet := func(t *testing.T, key string) string {
		cmd := exec.Command("git", "config", "--get", key)
		cmd.Env = append(os.Environ(), mirrorGitEnv()...)
		output, err := cmd.Output()
		require.NoError(t, err, key)
		return strings.TrimSpace(string(output))
	}

	t.Run("no inherited configuration", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_COUNT", "")
		assert.Equal(t, "false", gitConfigGet(t, "http.followRedirects"))
	})

	t.Run("keeps inherited configuration", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", "http.proxy")
		t.Setenv("GIT_CONFIG_VALUE_0", "http://proxy.example.com:3128")
		assert.Equal(t, "false", gitConfigGet(t, "http.followRedirects"))
		assert.Equal(t, "http://proxy.example.com:3128", gitConfigGet(t, "http.proxy"))
	})
}

func TestRemoteDefaultBranch(t *testing.T) {
	git := func(t *testing.T, dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, string(output))
	}

	source := t.TempDir()
	git(t, source, "init", "--initial-branch=trunk")
	git(t, source, "-c", "user.name=alice", "-c", "user.email=alice@example.com", "commit", "--allow-empty", "--message=initial")
	git(t, source, "branch", "release/v1")
	git(t, source, "symbolic-ref", "HEAD", "refs/heads/release/v1")

	got, err := remoteDefaultBranch(time.Minute, source)
	require.NoError(t, err)
	assert.Equal(t, "release/v1", got)
}
