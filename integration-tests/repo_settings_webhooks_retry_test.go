package integrationtests

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gogs.io/gogs/internal/database"
)

// retryCountingReceiver counts the requests it receives and answers with the
// status returned by decide for the zero-based attempt number.
type retryCountingReceiver struct {
	server *httptest.Server
	count  atomic.Int64
	uuids  []string
	mu     sync.Mutex
	decide func(attempt int64) int
}

func newRetryCountingReceiver(t *testing.T, decide func(attempt int64) int) *retryCountingReceiver {
	t.Helper()
	r := &retryCountingReceiver{decide: decide}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		attempt := r.count.Add(1) - 1
		r.mu.Lock()
		r.uuids = append(r.uuids, req.Header.Get("X-Gogs-Delivery"))
		r.mu.Unlock()
		w.WriteHeader(r.decide(attempt))
		_, _ = w.Write([]byte("receiver answer"))
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *retryCountingReceiver) Count() int64 { return r.count.Load() }

func (r *retryCountingReceiver) UUIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.uuids...)
}

type retryDelivery struct {
	UUID          string  `json:"uuid"`
	State         string  `json:"state"`
	Succeeded     bool    `json:"succeeded"`
	Attempts      int     `json:"attempts"`
	MaxAttempts   int     `json:"maxAttempts"`
	NextRetryAt   *string `json:"nextRetryAt"`
	FailureReason string  `json:"failureReason"`
	Response      *struct {
		Status int `json:"status"`
	} `json:"response"`
}

type retryWebhookDetail struct {
	ID            int64           `json:"id"`
	RetryMaxLimit int             `json:"retryMaxLimit"`
	Deliveries    []retryDelivery `json:"deliveries"`
}

type retryFailureList struct {
	Items []struct {
		UUID          string `json:"uuid"`
		Attempts      int    `json:"attempts"`
		MaxAttempts   int    `json:"maxAttempts"`
		FailureReason string `json:"failureReason"`
		URL           string `json:"url"`
	} `json:"items"`
}

func (c *client) retryWebhookDetail(t *testing.T, hookPath string) retryWebhookDetail {
	t.Helper()
	status, body := c.do(http.MethodGet, hookPath, nil)
	require.Equal(t, http.StatusOK, status, "response: %s", body)
	var detail retryWebhookDetail
	require.NoError(t, json.Unmarshal(body, &detail))
	return detail
}

func waitForRetryDelivery(t *testing.T, c *client, hookPath, uuid string, want func(d retryDelivery) bool) retryDelivery {
	t.Helper()
	var found retryDelivery
	require.Eventually(t, func() bool {
		detail := c.retryWebhookDetail(t, hookPath)
		for _, d := range detail.Deliveries {
			if d.UUID == uuid && want(d) {
				found = d
				return true
			}
		}
		return false
	}, 40*time.Second, 500*time.Millisecond, "retry delivery %s did not reach the expected state", uuid)
	return found
}

// TestRepoSettingsWebhookRetry verifies the bounded retry plan against the
// real server: a persistent 503 is retried once (RETRY_MAX=1) and then lands
// in the queryable failure queue with a sanitized reason, a target that
// recovers after the first failure succeeds on the retry, and two concurrent
// redelivery requests produce exactly one extra delivery.
func TestRepoSettingsWebhookRetry(t *testing.T) {
	t.Parallel()

	owner := seedUser(t, CreateUserOptions{})
	repo := seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true})
	c := authenticatedClient(t, owner)
	hooksPath := repoSettingsAPIPath(repo, "/settings/hooks")

	createRetryHook := func(url, secret string, retryMax int) int64 {
		t.Helper()
		var created struct {
			ID int64 `json:"id"`
		}
		c.doJSON(http.MethodPost, hooksPath, map[string]any{
			"type":        "gogs",
			"url":         url,
			"contentType": "json",
			"secret":      secret,
			"events":      "push_only",
			"active":      true,
			"retryMax":    retryMax,
		}, http.StatusCreated, &created)
		require.NotZero(t, created.ID)
		return created.ID
	}

	postTest := func(hookID int64) {
		t.Helper()
		hookPath := hooksPath + "/" + strconv.FormatInt(hookID, 10)
		status, body := c.do(http.MethodPost, hookPath+"/test", repoSettingsNoBody)
		require.Equal(t, http.StatusNoContent, status, "response: %s", body)
	}

	// Phase 1: the target keeps answering 503. With retryMax=1 the server makes
	// the initial attempt and one backoff retry (the first backoff step is
	// 10s), then records the terminal failure.
	t.Run("503 exhausts into failure queue", func(t *testing.T) {
		receiver := newRetryCountingReceiver(t, func(int64) int { return http.StatusServiceUnavailable })
		const secret = "retry-secret-marker-563"
		id := createRetryHook(receiver.server.URL+"/hook", secret, 1)
		hookPath := hooksPath + "/" + strconv.FormatInt(id, 10)
		postTest(id)

		require.Eventually(t, func() bool { return receiver.Count() == 2 }, 40*time.Second, 500*time.Millisecond,
			"expected the initial attempt plus one retry, got %d", receiver.Count())
		uuids := receiver.UUIDs()
		require.Len(t, uuids, 2)
		assert.Equal(t, uuids[0], uuids[1], "retries reuse the original delivery UUID")
		uuid := uuids[0]

		d := waitForRetryDelivery(t, c, hookPath, uuid, func(d retryDelivery) bool {
			return d.State == "failed" && d.Attempts == 2
		})
		assert.Equal(t, "failed", d.State)
		assert.Equal(t, 2, d.Attempts)
		assert.Equal(t, 2, d.MaxAttempts)
		assert.Contains(t, d.FailureReason, "503")

		// The queryable failure queue exposes the reason but not the secret,
		// signature or payload.
		var failures retryFailureList
		c.doJSON(http.MethodGet, hookPath+"/failures", nil, http.StatusOK, &failures)
		require.Len(t, failures.Items, 1)
		assert.Equal(t, uuid, failures.Items[0].UUID)
		assert.Contains(t, failures.Items[0].FailureReason, "503")

		rawStatus, rawBody := c.do(http.MethodGet, hookPath+"/failures", nil)
		require.Equal(t, http.StatusOK, rawStatus)
		assert.NotContains(t, string(rawBody), secret)
		assert.NotContains(t, string(rawBody), "signature")
		assert.NotContains(t, string(rawBody), "PayloadContent")

		task, err := database.Handle.HookTasks().GetByUUID(t.Context(), id, uuid)
		require.NoError(t, err)
		assert.Equal(t, database.HookTaskStateFailed, task.State)
		require.NotEmpty(t, task.Signature)
		assert.NotContains(t, string(rawBody), task.Signature)
	})

	// Phase 2: the target fails the first attempt with 503 and recovers on the
	// backoff retry, so the event is delivered without manual intervention.
	t.Run("recovery after backoff", func(t *testing.T) {
		receiver := newRetryCountingReceiver(t, func(attempt int64) int {
			if attempt == 0 {
				return http.StatusServiceUnavailable
			}
			return http.StatusOK
		})
		id := createRetryHook(receiver.server.URL+"/hook", "", 1)
		hookPath := hooksPath + "/" + strconv.FormatInt(id, 10)
		postTest(id)

		require.Eventually(t, func() bool { return receiver.Count() == 2 }, 40*time.Second, 500*time.Millisecond,
			"expected one failed attempt and one recovery retry, got %d", receiver.Count())
		uuids := receiver.UUIDs()
		require.Len(t, uuids, 2)
		assert.Equal(t, uuids[0], uuids[1])

		d := waitForRetryDelivery(t, c, hookPath, uuids[0], func(d retryDelivery) bool {
			return d.State == "succeeded" && d.Attempts == 2
		})
		assert.True(t, d.Succeeded)
		assert.Empty(t, d.FailureReason)
		require.NotNil(t, d.Response)
		assert.Equal(t, http.StatusOK, d.Response.Status)
	})

	// Phase 3: two simultaneous redelivery requests for one terminal failed
	// delivery must be coalesced by the server-side claim into one cycle.
	t.Run("concurrent redelivery is coalesced", func(t *testing.T) {
		receiver := newRetryCountingReceiver(t, func(int64) int { return http.StatusServiceUnavailable })
		const secret = "concurrent-secret-marker-563"
		id := createRetryHook(receiver.server.URL+"/hook", secret, 0)
		hookPath := hooksPath + "/" + strconv.FormatInt(id, 10)
		postTest(id)

		// Wait for the initial delivery to reach the terminal failed state.
		var uuid string
		require.Eventually(t, func() bool {
			detail := c.retryWebhookDetail(t, hookPath)
			for _, d := range detail.Deliveries {
				if d.State == "failed" {
					uuid = d.UUID
					return true
				}
			}
			return false
		}, 30*time.Second, 200*time.Millisecond, "initial delivery did not fail")
		require.NotEmpty(t, uuid)
		require.Eventually(t, func() bool { return receiver.Count() == 1 }, 10*time.Second, 100*time.Millisecond)

		statuses := concurrentRedeliver(t, c, hookPath+"/deliveries/"+uuid+"/redeliver", 2)
		assert.ElementsMatch(t, []int{http.StatusNoContent, http.StatusConflict}, statuses, "statuses: %v", statuses)

		// Exactly one redelivery attempt reaches the target.
		require.Eventually(t, func() bool { return receiver.Count() == 2 }, 20*time.Second, 200*time.Millisecond,
			"expected exactly one redelivery request, total count %d", receiver.Count())
		assert.Equal(t, int64(2), receiver.Count())

		task, err := database.Handle.HookTasks().GetByUUID(t.Context(), id, uuid)
		require.NoError(t, err)
		assert.Equal(t, database.HookTaskStateFailed, task.State)
		assert.Equal(t, 1, task.Attempts, "the controlled redelivery runs one fresh cycle")
	})
}

// concurrentRedeliver fires n identical redelivery requests at the same instant
// with the authenticated client's session cookie and returns their statuses.
func concurrentRedeliver(t *testing.T, c *client, path string, n int) []int {
	t.Helper()
	u, err := url.Parse(serverURL)
	require.NoError(t, err)
	var cookie strings.Builder
	for _, ck := range c.http.Jar.Cookies(u) {
		cookie.WriteString(ck.Name)
		cookie.WriteByte('=')
		cookie.WriteString(ck.Value)
		cookie.WriteString("; ")
	}

	statuses := make([]int, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			req, err := http.NewRequest(http.MethodPost, serverURL+path, strings.NewReader("{}"))
			if err != nil {
				statuses[i] = -1
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Cookie", cookie.String())
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				statuses[i] = -2
				return
			}
			defer func() { _ = resp.Body.Close() }()
			_, _ = io.Copy(io.Discard, resp.Body)
			statuses[i] = resp.StatusCode
		}(i)
	}
	close(start)
	wg.Wait()
	return statuses
}
