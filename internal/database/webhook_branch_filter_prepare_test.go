package database

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"unknwon.dev/x/logx"

	"gogs.io/gogs/internal/api/v1types"
)

func TestWebhookBranchFilterPrepare(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	t.Parallel()

	ctx := context.Background()
	s := &WebhooksStore{db: newTestDB(t, "WebhookBranchFilterPrepare")}
	t.Cleanup(func() {
		require.NoError(t, clearTables(t, s.db))
	})
	logger := logx.NewNoopLogger()
	_, repo := newTestOrgRepo(t, ctx, s)

	// filteredCDP selects push, create and delete and only accepts refs under
	// release/*. The raw branch glob is accepted by the matcher without
	// normalization, matching what a direct store caller could persist.
	filteredCDP := newTestWebhook(t, ctx, s, repo.ID, 0, HookEvents{Push: true, Create: true, Delete: true})
	filteredCDP.Secret = "filter-secret"
	filteredCDP.BranchFilter = []string{"release/*"}
	require.NoError(t, filteredCDP.UpdateEvent())
	require.NoError(t, s.Update(ctx, filteredCDP))

	// allCDP has the same event selection but no filter, so it keeps the old
	// behavior for every ref.
	allCDP := newTestWebhook(t, ctx, s, repo.ID, 0, HookEvents{Push: true, Create: true, Delete: true})
	allCDP.Secret = "all-secret"
	require.NoError(t, s.Update(ctx, allCDP))

	// pushOnly is filtered and selects only push, proving the filter never
	// overrides the original event selection.
	pushOnly := newTestWebhook(t, ctx, s, repo.ID, 0, HookEvents{Push: true})
	pushOnly.BranchFilter = []string{"refs/heads/release/*"}
	require.NoError(t, pushOnly.UpdateEvent())
	require.NoError(t, s.Update(ctx, pushOnly))

	// issuesFiltered selects an event without a branch ref and configures a
	// filter, which must not affect it.
	issuesFiltered := newTestWebhook(t, ctx, s, repo.ID, 0, HookEvents{Issues: true})
	issuesFiltered.BranchFilter = []string{"release/*"}
	require.NoError(t, issuesFiltered.UpdateEvent())
	require.NoError(t, s.Update(ctx, issuesFiltered))

	countTasks := func(hookID int64) int64 {
		var count int64
		require.NoError(t, s.db.Model(new(HookTask)).Where("hook_id = ?", hookID).Count(&count).Error)
		return count
	}
	push := func(ref string) {
		t.Helper()
		require.NoError(t, s.Prepare(ctx, logger, repo, HookEventTypePush, &v1types.WebhookPushPayload{Ref: ref}))
	}
	createBranch := func(name string) {
		t.Helper()
		require.NoError(t, s.Prepare(ctx, logger, repo, HookEventTypeCreate, &v1types.WebhookCreatePayload{
			Ref: name, RefType: "branch",
		}))
	}
	createTag := func(name string) {
		t.Helper()
		require.NoError(t, s.Prepare(ctx, logger, repo, HookEventTypeCreate, &v1types.WebhookCreatePayload{
			Ref: name, RefType: "tag",
		}))
	}
	deleteBranch := func(name string) {
		t.Helper()
		require.NoError(t, s.Prepare(ctx, logger, repo, HookEventTypeDelete, &v1types.WebhookDeletePayload{
			Ref: name, RefType: "branch",
		}))
	}
	deleteTag := func(name string) {
		t.Helper()
		require.NoError(t, s.Prepare(ctx, logger, repo, HookEventTypeDelete, &v1types.WebhookDeletePayload{
			Ref: name, RefType: "tag",
		}))
	}

	// The three branches from the task scenario.
	push("refs/heads/main")
	push("refs/heads/release/v1")
	push("refs/heads/release/v2")

	createBranch("release/v1")
	createBranch("main")
	createTag("v1")

	deleteBranch("release/v2")
	deleteBranch("main")
	deleteTag("v1")

	require.NoError(t, s.Prepare(ctx, logger, repo, HookEventTypeIssues, &v1types.WebhookIssuesPayload{}))

	// filteredCDP: two release pushes, one release branch create, one release
	// branch delete, and both tag events because tags have no branch ref.
	assert.Equal(t, int64(6), countTasks(filteredCDP.ID), "filteredCDP tasks")
	// allCDP receives every branch and tag event.
	assert.Equal(t, int64(9), countTasks(allCDP.ID), "allCDP tasks")
	// pushOnly receives only the two matching pushes; create/delete are not
	// selected.
	assert.Equal(t, int64(2), countTasks(pushOnly.ID), "pushOnly tasks")
	// The issues event is unaffected by the branch filter.
	assert.Equal(t, int64(1), countTasks(issuesFiltered.ID), "issuesFiltered tasks")

	// Every delivery of the filtered hook carries the signature of its
	// payload signed with the hook secret, and the event and ref are the ones
	// the server produced.
	var filteredTasks []*HookTask
	require.NoError(t, s.db.Where("hook_id = ?", filteredCDP.ID).Order("id ASC").Find(&filteredTasks).Error)
	require.Len(t, filteredTasks, 6)
	wantTasks := []struct {
		event HookEventType
		ref   string
	}{
		{HookEventTypePush, `refs/heads/release/v1`},
		{HookEventTypePush, `refs/heads/release/v2`},
		{HookEventTypeCreate, `"ref": "release/v1",`},
		{HookEventTypeCreate, `"ref": "v1",`},
		{HookEventTypeDelete, `"ref": "release/v2",`},
		{HookEventTypeDelete, `"ref": "v1",`},
	}
	for i, task := range filteredTasks {
		mac := hmac.New(sha256.New, []byte("filter-secret"))
		_, _ = mac.Write([]byte(task.PayloadContent))
		assert.Equal(t, hex.EncodeToString(mac.Sum(nil)), task.Signature, "signature of task %d", task.ID)
		assert.Equal(t, wantTasks[i].event, task.EventType, "event of task %d", task.ID)
		assert.Contains(t, task.PayloadContent, wantTasks[i].ref, "ref of task %d", task.ID)
		assert.False(t, task.IsDelivered)
		assert.NotEmpty(t, task.UUID)
	}

	// The branch create and delete tasks keep their ref_type, which is what
	// lets the filter distinguish them from tag events.
	assert.Contains(t, filteredTasks[2].PayloadContent, `"ref_type": "branch"`)
	assert.Contains(t, filteredTasks[3].PayloadContent, `"ref_type": "tag"`)
	assert.Contains(t, filteredTasks[4].PayloadContent, `"ref_type": "branch"`)
	assert.Contains(t, filteredTasks[5].PayloadContent, `"ref_type": "tag"`)

	// No task was ever created for the non-matching main branch of the
	// filtered hook.
	var mainCount int64
	require.NoError(t, s.db.Model(new(HookTask)).Where("hook_id = ?", filteredCDP.ID).
		Where("payload_content LIKE ?", `%"ref": "refs/heads/main"%`).Count(&mainCount).Error)
	assert.Zero(t, mainCount)
}

func TestWebhookBranchFilterUpdateAndQueuedSnapshot(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	t.Parallel()

	ctx := context.Background()
	s := &WebhooksStore{db: newTestDB(t, "WebhookBranchFilterUpdate")}
	t.Cleanup(func() {
		require.NoError(t, clearTables(t, s.db))
	})
	logger := logx.NewNoopLogger()
	_, repo := newTestOrgRepo(t, ctx, s)

	w := newTestWebhook(t, ctx, s, repo.ID, 0, HookEvents{Push: true})
	w.Secret = "old-secret"
	require.NoError(t, w.UpdateEvent())
	require.NoError(t, s.Update(ctx, w))

	mainPush := &v1types.WebhookPushPayload{Ref: "refs/heads/main"}
	require.NoError(t, s.Prepare(ctx, logger, repo, HookEventTypePush, mainPush))
	queued := listTestHookTasks(t, s)
	require.Len(t, queued, 1)
	oldTask := queued[0]
	oldSignature := oldTask.Signature
	oldPayload := oldTask.PayloadContent

	// Updating the configuration changes the rule for events prepared after
	// the update. Already queued deliveries keep their stored snapshot.
	w.BranchFilter = []string{"release/*"}
	w.Secret = "new-secret"
	require.NoError(t, w.UpdateEvent())
	require.NoError(t, s.Update(ctx, w))

	require.NoError(t, s.Prepare(ctx, logger, repo, HookEventTypePush, mainPush))
	assert.Len(t, listTestHookTasks(t, s), 1, "the updated filter rejects the main push immediately")

	releasePush := &v1types.WebhookPushPayload{Ref: "refs/heads/release/v1"}
	require.NoError(t, s.Prepare(ctx, logger, repo, HookEventTypePush, releasePush))
	tasks := listTestHookTasks(t, s)
	require.Len(t, tasks, 2)
	newTask := tasks[1]
	assert.Equal(t, w.ID, newTask.HookID)

	// The queued task is untouched by the configuration update.
	var storedOld HookTask
	require.NoError(t, s.db.First(&storedOld, oldTask.ID).Error)
	assert.Equal(t, oldSignature, storedOld.Signature)
	assert.Equal(t, oldPayload, storedOld.PayloadContent)
	assert.Equal(t, HookEventTypePush, storedOld.EventType)
	assert.Equal(t, w.URL, storedOld.URL)
	assert.False(t, storedOld.IsDelivered)

	// The new task is signed with the new secret.
	mac := hmac.New(sha256.New, []byte("new-secret"))
	_, _ = mac.Write([]byte(newTask.PayloadContent))
	assert.Equal(t, hex.EncodeToString(mac.Sum(nil)), newTask.Signature)

	// Both deliveries are still queued and ordered by creation for the worker.
	hookTasks := &HookTasksStore{db: s.db}
	pending, err := hookTasks.listUndelivered(ctx, repo.ID)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	assert.Equal(t, []int64{oldTask.ID, newTask.ID}, []int64{pending[0].ID, pending[1].ID})
}
