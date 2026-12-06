package database

import (
	"context"
	"sync"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"unknwon.dev/x/logx"

	"gogs.io/gogs/internal/conf"
)

func TestIssueDependencies(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	t.Parallel()

	ctx := context.Background()
	db := newTestDB(t, "IssueDependenciesStore")
	issues := &IssuesStore{db: db}
	deps := newIssueDependenciesStore(db)
	logger := logx.NewNoopLogger()

	conf.SetMockServer(t, conf.ServerOpts{})
	conf.SetMockSSH(t, conf.SSHOpts{})
	conf.SetMockUI(t, conf.UIOpts{IssuePagingNum: 2})

	t.Run("chain cycle self and cross repo", func(t *testing.T) {
		t.Cleanup(func() { require.NoError(t, clearTables(t, db)) })

		repo := newTestIssueRepo(t, ctx, db, "dep-chain-owner")
		otherRepo := newTestIssueRepo(t, ctx, db, "dep-chain-other")

		a := newTestIssue(t, ctx, issues, repo, "A root")
		b := newTestIssue(t, ctx, issues, repo, "B middle")
		c := newTestIssue(t, ctx, issues, repo, "C leaf")
		d := newTestIssue(t, ctx, issues, otherRepo, "D other repo")

		_, err := deps.Add(ctx, b, a)
		require.NoError(t, err)
		_, err = deps.Add(ctx, c, b)
		require.NoError(t, err)

		blockersC, err := deps.ListDirectBlockers(ctx, c.ID)
		require.NoError(t, err)
		require.Equal(t, []int64{b.ID}, issueIDs(blockersC))

		blockersB, err := deps.ListDirectBlockers(ctx, b.ID)
		require.NoError(t, err)
		require.Equal(t, []int64{a.ID}, issueIDs(blockersB))

		dependentsA, err := deps.ListDependents(ctx, a.ID)
		require.NoError(t, err)
		require.Equal(t, []int64{b.ID}, issueIDs(dependentsA))

		dependentsB, err := deps.ListDependents(ctx, b.ID)
		require.NoError(t, err)
		require.Equal(t, []int64{c.ID}, issueIDs(dependentsB))

		// The attempted C -> A edge closes the A -> B -> C chain.
		_, err = deps.Add(ctx, a, c)
		require.Error(t, err)
		assert.True(t, IsErrIssueDependencyCycle(err), "expected cycle error, got %v", err)

		// Self reference.
		_, err = deps.Add(ctx, a, a)
		require.Error(t, err)
		assert.True(t, IsErrIssueDependencySelf(err), "expected self error, got %v", err)

		// Cross repository pair.
		_, err = deps.Add(ctx, a, d)
		require.Error(t, err)
		assert.True(t, IsErrIssueDependencyCrossRepo(err), "expected cross-repo error, got %v", err)

		// Duplicate relation is idempotent and creates no second row.
		_, err = deps.Add(ctx, c, b)
		require.NoError(t, err)
		var count int64
		require.NoError(t, db.Model(new(IssueDependency)).Count(&count).Error)
		assert.Equal(t, int64(2), count)

		// The rejected cycle and invalid relations left no rows.
		var pairs []IssueDependency
		require.NoError(t, db.Order("id").Find(&pairs).Error)
		require.Len(t, pairs, 2)
		assert.Equal(t, repo.ID, pairs[0].RepoID)
		assert.Equal(t, b.ID, pairs[0].IssueID)
		assert.Equal(t, a.ID, pairs[0].BlockerID)
		assert.Positive(t, pairs[0].ID)
		assert.Equal(t, c.ID, pairs[1].IssueID)
		assert.Equal(t, b.ID, pairs[1].BlockerID)

		// Removing a relation lets the formerly cyclic edge be added.
		require.NoError(t, deps.Delete(ctx, c.ID, b.ID))
		_, err = deps.Add(ctx, a, c)
		require.NoError(t, err)
	})

	t.Run("close gate and reopen warning", func(t *testing.T) {
		t.Cleanup(func() { require.NoError(t, clearTables(t, db)) })

		repo := newTestIssueRepo(t, ctx, db, "dep-close-owner")
		a := newTestIssue(t, ctx, issues, repo, "A")
		b := newTestIssue(t, ctx, issues, repo, "B")
		c := newTestIssue(t, ctx, issues, repo, "C")
		_, err := deps.Add(ctx, b, a)
		require.NoError(t, err)
		_, err = deps.Add(ctx, c, b)
		require.NoError(t, err)

		// Closing C while both prerequisites are open is rejected and leaves
		// C open without a close event.
		err = issues.ChangeStatus(ctx, logger, repo.Owner, repo, c, true)
		require.Error(t, err)
		var blocked ErrIssueBlocked
		require.True(t, errors.As(err, &blocked), "expected ErrIssueBlocked, got %v", err)
		assert.Equal(t, c.Index, blocked.IssueIndex)
		assert.Equal(t, []int64{a.ID, b.ID}, issueIDs(blocked.Blockers))
		assert.Contains(t, err.Error(), "#1")
		assert.Contains(t, err.Error(), "#2")

		gotC, err := issues.GetByID(ctx, c.ID)
		require.NoError(t, err)
		assert.False(t, gotC.IsClosed)
		var closeComments int64
		require.NoError(t, db.Model(new(Comment)).Where("issue_id = ? AND type = ?", c.ID, CommentTypeClose).Count(&closeComments).Error)
		assert.Equal(t, int64(0), closeComments)

		// Closing the root A does not yet allow closing C because B is open.
		require.NoError(t, issues.ChangeStatus(ctx, logger, repo.Owner, repo, a, true))
		err = issues.ChangeStatus(ctx, logger, repo.Owner, repo, c, true)
		require.Error(t, err)
		assert.True(t, IsErrIssueBlocked(err))
		var blockedAgain ErrIssueBlocked
		require.True(t, errors.As(err, &blockedAgain))
		assert.Equal(t, []int64{b.ID}, issueIDs(blockedAgain.Blockers))

		// B can close now that A is closed, then C can close.
		require.NoError(t, issues.ChangeStatus(ctx, logger, repo.Owner, repo, b, true))
		require.NoError(t, issues.ChangeStatus(ctx, logger, repo.Owner, repo, c, true))
		gotC, err = issues.GetByID(ctx, c.ID)
		require.NoError(t, err)
		assert.True(t, gotC.IsClosed)
		gotB, err := issues.GetByID(ctx, b.ID)
		require.NoError(t, err)
		assert.True(t, gotB.IsClosed)

		// Reopening A keeps B and C closed as history, but the transitive
		// blocker closure of each now contains the open A.
		require.NoError(t, issues.ChangeStatus(ctx, logger, repo.Owner, repo, a, false))
		gotA, err := issues.GetByID(ctx, a.ID)
		require.NoError(t, err)
		assert.False(t, gotA.IsClosed)
		gotB, err = issues.GetByID(ctx, b.ID)
		require.NoError(t, err)
		assert.True(t, gotB.IsClosed, "B keeps its closed history")
		gotC, err = issues.GetByID(ctx, c.ID)
		require.NoError(t, err)
		assert.True(t, gotC.IsClosed, "C keeps its closed history")

		openForB, err := deps.OpenBlockers(ctx, b.ID)
		require.NoError(t, err)
		assert.Equal(t, []int64{a.ID}, issueIDs(openForB))
		openForC, err := deps.OpenBlockers(ctx, c.ID)
		require.NoError(t, err)
		assert.Equal(t, []int64{a.ID}, issueIDs(openForC), "transitive warning reaches C")
	})

	t.Run("delete cleans relations on both sides", func(t *testing.T) {
		t.Cleanup(func() { require.NoError(t, clearTables(t, db)) })

		repo := newTestIssueRepo(t, ctx, db, "dep-delete-owner")
		p := newTestIssue(t, ctx, issues, repo, "P prerequisite")
		q := newTestIssue(t, ctx, issues, repo, "Q dependent")
		r := newTestIssue(t, ctx, issues, repo, "R other dependent")
		_, err := deps.Add(ctx, q, p) // Q blocked by P
		require.NoError(t, err)
		_, err = deps.Add(ctx, r, p) // R blocked by P
		require.NoError(t, err)

		// Deleting Q removes the relation where Q is the blocked side.
		require.NoError(t, issues.Delete(ctx, logger, q))
		var remaining []IssueDependency
		require.NoError(t, db.Find(&remaining).Error)
		require.Len(t, remaining, 1)
		assert.Equal(t, r.ID, remaining[0].IssueID)
		assert.Equal(t, p.ID, remaining[0].BlockerID)

		// Deleting P removes the relation where P is the blocker side.
		require.NoError(t, issues.Delete(ctx, logger, p))
		var count int64
		require.NoError(t, db.Model(new(IssueDependency)).Count(&count).Error)
		assert.Equal(t, int64(0), count)

		// The deleted issues are gone too.
		var issueCount int64
		require.NoError(t, db.Model(new(Issue)).Where("id IN ?", []int64{p.ID, q.ID}).Count(&issueCount).Error)
		assert.Equal(t, int64(0), issueCount)
	})

	t.Run("concurrent closes respect the gate", func(t *testing.T) {
		t.Cleanup(func() { require.NoError(t, clearTables(t, db)) })

		repo := newTestIssueRepo(t, ctx, db, "dep-race-owner")
		b := newTestIssue(t, ctx, issues, repo, "B blocker")
		c := newTestIssue(t, ctx, issues, repo, "C blocked")
		_, err := deps.Add(ctx, c, b)
		require.NoError(t, err)

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		closeB := func() {
			defer wg.Done()
			<-start
			errs <- issues.ChangeStatus(ctx, logger, repo.Owner, repo, b, true)
		}
		closeC := func() {
			defer wg.Done()
			<-start
			errs <- issues.ChangeStatus(ctx, logger, repo.Owner, repo, c, true)
		}
		wg.Add(2)
		go closeB()
		go closeC()
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			// On SQLite write contention can surface as a driver error; the
			// invariant below is what must hold on every database.
			if err != nil && !IsErrIssueBlocked(err) {
				t.Logf("concurrent close returned non-blocking error: %v", err)
			}
		}

		gotB, err := issues.GetByID(ctx, b.ID)
		require.NoError(t, err)
		gotC, err := issues.GetByID(ctx, c.ID)
		require.NoError(t, err)
		assert.False(t, gotC.IsClosed && !gotB.IsClosed,
			"C must never be closed while its blocker B is open: B closed=%v C closed=%v", gotB.IsClosed, gotC.IsClosed)
	})
}
