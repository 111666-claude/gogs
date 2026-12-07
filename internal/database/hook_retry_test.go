package database

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"unknwon.dev/x/logx"
)

// hookRetryReceived is one request a retry receiver got.
type hookRetryReceived struct {
	uuid    string
	body    []byte
	headers http.Header
}

// hookRetryReceiver is an httptest target that counts requests and answers
// according to the attempt number (0-based, in arrival order).
type hookRetryReceiver struct {
	server  *httptest.Server
	mu      sync.Mutex
	count   int
	got     []hookRetryReceived
	respond func(attempt int, w http.ResponseWriter, r *http.Request)
}

func newHookRetryReceiver(t *testing.T, respond func(attempt int, w http.ResponseWriter, r *http.Request)) *hookRetryReceiver {
	t.Helper()
	r := &hookRetryReceiver{respond: respond}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		attempt := r.count
		r.count++
		r.got = append(r.got, hookRetryReceived{
			uuid:    req.Header.Get("X-Gogs-Delivery"),
			body:    body,
			headers: req.Header.Clone(),
		})
		r.mu.Unlock()
		r.respond(attempt, w, req)
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *hookRetryReceiver) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

func (r *hookRetryReceiver) Requests() []hookRetryReceived {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hookRetryReceived(nil), r.got...)
}

func overrideHookRetryBackoff(t *testing.T, delay time.Duration) {
	t.Helper()
	old := hookRetryBackoff
	hookRetryBackoff = func(int) time.Duration { return delay }
	t.Cleanup(func() { hookRetryBackoff = old })
}

func overrideHookHTTPTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	old := hookHTTPTimeout
	hookHTTPTimeout = func() time.Duration { return timeout }
	t.Cleanup(func() { hookHTTPTimeout = old })
}

// allowLoopbackHookTargets lets the httptest receivers on 127.0.0.1 pass the
// SSRF guard. All tests that override package variables run serially.
func allowLoopbackHookTargets(t *testing.T) {
	t.Helper()
	old := hookLocalNetworkAllowlist
	hookLocalNetworkAllowlist = func() []string { return []string{"127.0.0.1", "localhost"} }
	t.Cleanup(func() { hookLocalNetworkAllowlist = old })
}

// driveHookTask runs the retry sweep until the task reaches a terminal state
// or the round budget is exhausted. With the backoff overridden to zero,
// every scheduled retry is immediately due.
func driveHookTask(t *testing.T, ctx context.Context, s *HookTasksStore, webhooks *WebhooksStore, hookID int64, uuid string, rounds int) *HookTask {
	t.Helper()
	logger := logx.NewNoopLogger()
	var task *HookTask
	for range rounds {
		delivered, err := s.RunRetrySweep(ctx, logger, webhooks, time.Now())
		require.NoError(t, err)
		task, err = s.GetByUUID(ctx, hookID, uuid)
		require.NoError(t, err)
		if task.State == HookTaskStateSucceeded || task.State == HookTaskStateFailed {
			return task
		}
		require.NotZero(t, delivered, "expected a due attempt for %s", uuid)
	}
	t.Fatalf("task %s did not reach a terminal state after %d rounds (state=%d attempts=%d)", uuid, rounds, task.State, task.Attempts)
	return nil
}

func newRetryTask(t *testing.T, s *HookTasksStore, webhook *Webhook, uuid, targetURL string, maxAttempts int) *HookTask {
	t.Helper()
	task := &HookTask{
		RepoID:         webhook.RepoID,
		HookID:         webhook.ID,
		UUID:           uuid,
		Type:           GOGS,
		URL:            targetURL,
		Signature:      "SIGNATURE_LEAK_MARKER_9f3c",
		PayloadContent: `{"event":"push","secret":"PAYLOAD_LEAK_MARKER_9f3c"}`,
		ContentType:    JSON,
		EventType:      HookEventTypePush,
		MaxAttempts:    maxAttempts,
	}
	require.NoError(t, s.db.Create(task).Error)
	return task
}

func TestHookRetryBackoffPlan(t *testing.T) {
	old := hookRetryBackoff
	t.Cleanup(func() { hookRetryBackoff = old })

	now := time.Unix(1_700_000_000, 0)
	task := &HookTask{Attempts: 1, MaxAttempts: 6, IsSucceed: false, ResponseInfo: &HookResponse{Status: http.StatusServiceUnavailable}}
	next := nextHookTaskState(task, now)
	assert.Equal(t, HookTaskStateRetrying, next)
	assert.Equal(t, now.Add(10*time.Second).UnixNano(), task.NextRetryAt)
	assert.Equal(t, "HTTP 503 Service Unavailable", task.FailureReason)

	for attempt, want := range map[int]time.Duration{
		1: 10 * time.Second,
		2: 30 * time.Second,
		3: time.Minute,
		4: 5 * time.Minute,
		5: 15 * time.Minute,
		6: time.Hour,
		7: time.Hour,
	} {
		assert.Equal(t, want, hookRetryBackoff(attempt), "attempt %d", attempt)
	}

	// The last attempt exhausts the budget and becomes the terminal queue row.
	task = &HookTask{Attempts: 3, MaxAttempts: 3, IsSucceed: false, ResponseInfo: &HookResponse{Status: http.StatusBadGateway}}
	next = nextHookTaskState(task, now)
	assert.Equal(t, HookTaskStateFailed, next)
	assert.Zero(t, task.NextRetryAt)
	assert.Equal(t, "HTTP 502 Bad Gateway", task.FailureReason)
}

// A target that keeps answering 503 is tried once per budget step and then
// lands in the terminal failure queue with a queryable, sanitized reason.
func TestHookRetry503Exhausts(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	allowLoopbackHookTargets(t)
	ctx := context.Background()
	db := newTestDB(t, "HookRetry503")
	webhooks := &WebhooksStore{db: db}
	hookTasks := &HookTasksStore{db: db}

	receiver := newHookRetryReceiver(t, func(attempt int, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("temporarily unavailable"))
	})
	targetURL := receiver.server.URL + "/hook?access_token=URL_TOKEN_MARKER_9f3c"

	webhook := newTestWebhook(t, ctx, webhooks, 1, 0, HookEvents{})
	webhook.RetryMax = 2
	require.NoError(t, webhooks.Update(ctx, webhook))
	task := newRetryTask(t, hookTasks, webhook, "retry-503", targetURL, webhook.RetryMax+1)
	overrideHookRetryBackoff(t, 0)

	got := driveHookTask(t, ctx, hookTasks, webhooks, webhook.ID, task.UUID, 10)

	// Initial attempt plus two automatic retries.
	assert.Equal(t, 3, receiver.Count(), "request count for the 503 scenario")
	for _, req := range receiver.Requests() {
		assert.Equal(t, task.UUID, req.uuid, "every retry reuses the original delivery UUID")
	}

	assert.Equal(t, HookTaskStateFailed, got.State)
	assert.Equal(t, 3, got.Attempts)
	assert.Equal(t, 3, got.MaxAttempts)
	assert.Zero(t, got.NextRetryAt)
	assert.False(t, got.IsSucceed)
	require.NotNil(t, got.ResponseInfo)
	assert.Equal(t, http.StatusServiceUnavailable, got.ResponseInfo.Status)
	assert.Contains(t, got.FailureReason, "503")
	assert.Contains(t, got.FailureReason, "Service Unavailable")

	// The webhook last status reflects the failed delivery.
	hook, err := webhooks.GetOfRepo(ctx, 1, webhook.ID)
	require.NoError(t, err)
	assert.Equal(t, HookStatus(HookStatusFailed), hook.LastStatus)

	// The terminal failure queue is queryable and carries only safe fields.
	failures, err := hookTasks.ListFailures(ctx, webhook.ID, 1, 10)
	require.NoError(t, err)
	require.Len(t, failures, 1)
	failure := failures[0]
	assert.Equal(t, task.UUID, failure.UUID)
	assert.Equal(t, 3, failure.Attempts)
	assert.Contains(t, failure.FailureReason, "503")
	assert.NotContains(t, failure.URL, "URL_TOKEN_MARKER_9f3c")
	assert.NotContains(t, failure.URL, "access_token")
	raw, err := json.Marshal(failure)
	require.NoError(t, err)
	for _, marker := range []string{"PAYLOAD_LEAK_MARKER_9f3c", "SIGNATURE_LEAK_MARKER_9f3c", "URL_TOKEN_MARKER_9f3c", "access_token"} {
		assert.NotContains(t, string(raw), marker, "failure queue leaks %s", marker)
	}
}

// A target that accepts the connection but never answers within the timeout
// is classified as a timeout failure and retried under the same budget.
func TestHookRetryTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	allowLoopbackHookTargets(t)
	ctx := context.Background()
	db := newTestDB(t, "HookRetryTimeout")
	webhooks := &WebhooksStore{db: db}
	hookTasks := &HookTasksStore{db: db}

	receiver := newHookRetryReceiver(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})
	targetURL := receiver.server.URL + "/hook?access_token=TIMEOUT_TOKEN_MARKER"

	webhook := newTestWebhook(t, ctx, webhooks, 1, 0, HookEvents{})
	webhook.RetryMax = 1
	require.NoError(t, webhooks.Update(ctx, webhook))
	task := newRetryTask(t, hookTasks, webhook, "retry-timeout", targetURL, webhook.RetryMax+1)
	overrideHookRetryBackoff(t, 0)
	overrideHookHTTPTimeout(t, 120*time.Millisecond)

	start := time.Now()
	got := driveHookTask(t, ctx, hookTasks, webhooks, webhook.ID, task.UUID, 10)
	elapsed := time.Since(start)

	assert.Equal(t, 2, receiver.Count(), "initial attempt plus one retry on timeout")
	assert.Less(t, elapsed, 3*time.Second, "timeout attempts should use the short test timeout")
	assert.Equal(t, HookTaskStateFailed, got.State)
	assert.Equal(t, 2, got.Attempts)
	assert.Contains(t, got.FailureReason, "timed out")
	assert.NotContains(t, got.FailureReason, "TIMEOUT_TOKEN_MARKER", "the URL query must not reach the failure reason")

	failures, err := hookTasks.ListFailures(ctx, webhook.ID, 1, 10)
	require.NoError(t, err)
	require.Len(t, failures, 1)
	raw, err := json.Marshal(failures[0])
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "TIMEOUT_TOKEN_MARKER")
}

// A target that fails twice with 503 and then recovers succeeds on the third
// request, without exhausting the budget or entering the failure queue.
func TestHookRetryRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	allowLoopbackHookTargets(t)
	ctx := context.Background()
	db := newTestDB(t, "HookRetryRecovery")
	webhooks := &WebhooksStore{db: db}
	hookTasks := &HookTasksStore{db: db}

	receiver := newHookRetryReceiver(t, func(attempt int, w http.ResponseWriter, _ *http.Request) {
		if attempt < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("recovered"))
	})

	webhook := newTestWebhook(t, ctx, webhooks, 1, 0, HookEvents{})
	webhook.RetryMax = 3
	require.NoError(t, webhooks.Update(ctx, webhook))
	task := newRetryTask(t, hookTasks, webhook, "retry-recovery", receiver.server.URL+"/hook", webhook.RetryMax+1)
	overrideHookRetryBackoff(t, 0)

	got := driveHookTask(t, ctx, hookTasks, webhooks, webhook.ID, task.UUID, 10)

	assert.Equal(t, 3, receiver.Count(), "two 503s then one recovery")
	assert.Equal(t, HookTaskStateSucceeded, got.State)
	assert.True(t, got.IsSucceed)
	assert.Equal(t, 3, got.Attempts)
	assert.Zero(t, got.NextRetryAt)
	assert.Empty(t, got.FailureReason)
	require.NotNil(t, got.ResponseInfo)
	assert.Equal(t, http.StatusOK, got.ResponseInfo.Status)
	assert.Equal(t, "recovered", got.ResponseInfo.Body)

	failures, err := hookTasks.ListFailures(ctx, webhook.ID, 1, 10)
	require.NoError(t, err)
	assert.Empty(t, failures)

	hook, err := webhooks.GetOfRepo(ctx, 1, webhook.ID)
	require.NoError(t, err)
	assert.Equal(t, HookStatus(HookStatusSucceed), hook.LastStatus)
}

// Two concurrent redelivery requests for the same terminal delivery compete
// for one conditional claim. Exactly one cycle is started, so the target gets
// exactly one extra request. A second double click after the cycle finishes
// is likewise coalesced.
func TestHookRedeliveryConcurrentClaims(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	allowLoopbackHookTargets(t)
	ctx := context.Background()
	db := newTestDB(t, "HookRedeliveryConcurrent")
	webhooks := &WebhooksStore{db: db}
	hookTasks := &HookTasksStore{db: db}

	receiver := newHookRetryReceiver(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	webhook := newTestWebhook(t, ctx, webhooks, 1, 0, HookEvents{})
	webhook.RetryMax = 0
	require.NoError(t, webhooks.Update(ctx, webhook))

	// A terminal failed delivery from the earlier 503 exhaustion.
	task := newRetryTask(t, hookTasks, webhook, "redeliver-concurrent", receiver.server.URL+"/hook", 3)
	task.IsDelivered = true
	task.IsSucceed = false
	task.State = HookTaskStateFailed
	task.Attempts = 3
	require.NoError(t, hookTasks.Update(ctx, task))

	claimWave := func() (won int, inProgress int, otherErr error) {
		t.Helper()
		const n = 2
		start := make(chan struct{})
		var wg sync.WaitGroup
		var mu sync.Mutex
		errs := make([]error, n)
		for i := range n {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_, err := hookTasks.ClaimRedelivery(ctx, webhook.ID, task.UUID, webhook.RetryMax+1)
				mu.Lock()
				errs[i] = err
				mu.Unlock()
			}(i)
		}
		close(start)
		wg.Wait()
		for _, err := range errs {
			switch {
			case err == nil:
				won++
			case stderrors.Is(err, ErrHookTaskRedeliveryInProgress):
				inProgress++
			default:
				otherErr = err
			}
		}
		return won, inProgress, otherErr
	}

	won, inProgress, err := claimWave()
	require.NoError(t, err)
	assert.Equal(t, 1, won, "exactly one concurrent redelivery claim wins")
	assert.Equal(t, 1, inProgress, "the double-clicked request is rejected as in progress")
	assert.Equal(t, 0, receiver.Count(), "no request is sent by the claim itself")

	// The single claimed cycle is delivered by the worker.
	delivered, err := hookTasks.RunRetrySweep(ctx, logx.NewNoopLogger(), webhooks, time.Now())
	require.NoError(t, err)
	assert.Equal(t, 1, delivered)
	assert.Equal(t, 1, receiver.Count(), "exactly one redelivery request reaches the target")
	got, err := hookTasks.GetByUUID(ctx, webhook.ID, task.UUID)
	require.NoError(t, err)
	assert.Equal(t, HookTaskStateSucceeded, got.State)
	assert.Equal(t, 1, got.Attempts, "the redelivery starts a fresh attempt cycle")

	// A second concurrent double click on the now-succeeded delivery is again
	// coalesced into one claim and one request.
	won, inProgress, err = claimWave()
	require.NoError(t, err)
	assert.Equal(t, 1, won)
	assert.Equal(t, 1, inProgress)
	delivered, err = hookTasks.RunRetrySweep(ctx, logx.NewNoopLogger(), webhooks, time.Now())
	require.NoError(t, err)
	assert.Equal(t, 1, delivered)
	assert.Equal(t, 2, receiver.Count(), "the second controlled redelivery adds exactly one request")
}

// ClaimRedelivery validates ownership and rejects rows already queued.
func TestHookClaimRedeliveryCases(t *testing.T) {

	ctx := context.Background()
	db := newTestDB(t, "HookClaimRedeliveryCases")
	webhooks := &WebhooksStore{db: db}
	hookTasks := &HookTasksStore{db: db}
	webhook := newTestWebhook(t, ctx, webhooks, 1, 0, HookEvents{})

	terminal := newRetryTask(t, hookTasks, webhook, "terminal", "http://127.0.0.1:1/hook", 1)
	terminal.IsDelivered = true
	terminal.State = HookTaskStateFailed
	require.NoError(t, hookTasks.Update(ctx, terminal))

	claimed, err := hookTasks.ClaimRedelivery(ctx, webhook.ID, terminal.UUID, 1)
	require.NoError(t, err)
	assert.False(t, claimed.IsDelivered)
	assert.Equal(t, HookTaskStatePending, claimed.State)
	assert.Zero(t, claimed.Attempts)

	// The same row is now queued, so another claim is rejected.
	_, err = hookTasks.ClaimRedelivery(ctx, webhook.ID, terminal.UUID, 1)
	assert.ErrorIs(t, err, ErrHookTaskRedeliveryInProgress)

	pending := newRetryTask(t, hookTasks, webhook, "pending", "http://127.0.0.1:1/hook", 1)
	pending.State = HookTaskStatePending
	pending.IsDelivered = false
	require.NoError(t, hookTasks.Update(ctx, pending))
	_, err = hookTasks.ClaimRedelivery(ctx, webhook.ID, pending.UUID, 1)
	assert.ErrorIs(t, err, ErrHookTaskRedeliveryInProgress)

	_, err = hookTasks.ClaimRedelivery(ctx, webhook.ID, "missing", 1)
	assert.True(t, IsHookTaskNotExist(err))
	_, err = hookTasks.ClaimRedelivery(ctx, webhook.ID+1, terminal.UUID, 1)
	assert.True(t, IsHookTaskNotExist(err))
}

// Deleting the hook removes its tasks, so scheduled retries have nothing to
// deliver and the sweep stays empty.
func TestHookRetryDeletedHookInvalidates(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	allowLoopbackHookTargets(t)
	ctx := context.Background()
	db := newTestDB(t, "HookRetryDeleted")
	webhooks := &WebhooksStore{db: db}
	hookTasks := &HookTasksStore{db: db}
	receiver := newHookRetryReceiver(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	webhook := newTestWebhook(t, ctx, webhooks, 1, 0, HookEvents{})
	task := newRetryTask(t, hookTasks, webhook, "retry-deleted", receiver.server.URL+"/hook", 3)
	task.IsDelivered = true
	task.State = HookTaskStateRetrying
	task.Attempts = 1
	task.NextRetryAt = time.Now().Add(time.Hour).UnixNano()
	require.NoError(t, hookTasks.Update(ctx, task))

	require.NoError(t, webhooks.DeleteOfRepo(ctx, 1, webhook.ID))

	_, err := webhooks.GetOfRepo(ctx, 1, webhook.ID)
	assert.True(t, IsErrWebhookNotExist(err))
	tasks, err := hookTasks.ListByWebhook(ctx, webhook.ID, 1, 10)
	require.NoError(t, err)
	assert.Empty(t, tasks)

	delivered, err := hookTasks.RunRetrySweep(ctx, logx.NewNoopLogger(), webhooks, time.Now())
	require.NoError(t, err)
	assert.Zero(t, delivered)
	assert.Zero(t, receiver.Count(), "no request may be sent for a deleted hook")
}

// prepareHookTasks snapshots the hook retry budget onto every created task.
func TestPrepareHookTasksSnapshotsRetryMax(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t, "PrepareHookTasksRetry")
	webhooks := &WebhooksStore{db: db}
	hookTasks := &HookTasksStore{db: db}

	webhook := newTestWebhook(t, ctx, webhooks, 1, 0, HookEvents{})
	webhook.RetryMax = 2
	require.NoError(t, webhooks.Update(ctx, webhook))

	p := &fakeHookPayloader{data: []byte(`{"hello":"world"}`)}
	require.NoError(t, webhooks.prepareHookTasks(ctx, logx.NewNoopLogger(), &Repository{ID: 1}, HookEventTypePush, p, []*Webhook{webhook}))

	tasks, err := hookTasks.ListByWebhook(ctx, webhook.ID, 1, 10)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	assert.Equal(t, 3, tasks[0].MaxAttempts)
	assert.Equal(t, HookTaskStatePending, tasks[0].State)
}

type fakeHookPayloader struct {
	data []byte
}

func (p *fakeHookPayloader) JSONPayload() ([]byte, error) {
	return p.data, nil
}
