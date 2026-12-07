package database

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"gorm.io/gorm"
	"unknwon.dev/x/logx"

	"gogs.io/gogs/internal/conf"
)

// HookTaskState is the lifecycle state of a single delivery row.
type HookTaskState int

const (
	// HookTaskStatePending means the delivery is waiting for its first or
	// next immediate attempt (a new event or a controlled redelivery).
	HookTaskStatePending HookTaskState = 0
	// HookTaskStateRetrying means an attempt failed and the next attempt is
	// scheduled at NextRetryAt.
	HookTaskStateRetrying HookTaskState = 1
	// HookTaskStateSucceeded means the last attempt was accepted.
	HookTaskStateSucceeded HookTaskState = 2
	// HookTaskStateFailed is the terminal failure queue state: the bounded
	// retry budget is exhausted and the sanitized FailureReason is stored.
	HookTaskStateFailed HookTaskState = 3
	// HookTaskStateDelivering means an attempt has been claimed and the HTTP
	// request is in flight.
	HookTaskStateDelivering HookTaskState = 4
)

// Name returns the stable wire name of the state.
func (s HookTaskState) Name() string {
	switch s {
	case HookTaskStatePending:
		return "pending"
	case HookTaskStateRetrying:
		return "retrying"
	case HookTaskStateSucceeded:
		return "succeeded"
	case HookTaskStateFailed:
		return "failed"
	case HookTaskStateDelivering:
		return "delivering"
	}
	return "unknown"
}

// hookRetryBackoffSteps is the backoff plan between automatic attempts. The
// delay after failed attempt number n uses step n-1 and stays at the last
// step once the plan is exhausted.
var hookRetryBackoffSteps = []time.Duration{
	10 * time.Second,
	30 * time.Second,
	time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	time.Hour,
}

// hookRetryBackoff returns the delay before the automatic retry after the
// attempt numbered attempt (1-based). It is a variable so tests can replace
// the long plan with a short one.
var hookRetryBackoff = func(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > len(hookRetryBackoffSteps) {
		return hookRetryBackoffSteps[len(hookRetryBackoffSteps)-1]
	}
	return hookRetryBackoffSteps[attempt-1]
}

// hookRetrySweepInterval is how often the background worker looks for retries
// whose backoff has elapsed and wakes the queue for their repositories.
var hookRetrySweepInterval = time.Second

// hookHTTPTimeout is the timeout of one delivery HTTP request. It is a
// variable so tests can force a fast timeout without changing global config.
var hookHTTPTimeout = func() time.Duration {
	if conf.Webhook.DeliverTimeout > 0 {
		return time.Duration(conf.Webhook.DeliverTimeout) * time.Second
	}
	return 15 * time.Second
}

// maxHookFailureReasonLen bounds the stored failure reason so a verbose
// target error cannot inflate the failure queue row.
const maxHookFailureReasonLen = 300

// DefaultHookRetryMaxLimit is the built-in hard cap used when the
// configuration does not set [webhook] RETRY_MAX_LIMIT, e.g., in tests.
const DefaultHookRetryMaxLimit = 5

// EffectiveHookRetryMaxLimit returns the configured per-hook retry cap with
// the built-in fallback.
func EffectiveHookRetryMaxLimit() int {
	if conf.Webhook.RetryMaxLimit > 0 {
		return conf.Webhook.RetryMaxLimit
	}
	return DefaultHookRetryMaxLimit
}

// NormalizeHookRetryMax clamps a per-webhook retry count into the configured
// bounded range.
func NormalizeHookRetryMax(retryMax int) int {
	if retryMax < 0 {
		return 0
	}
	if limit := EffectiveHookRetryMaxLimit(); retryMax > limit {
		return limit
	}
	return retryMax
}

// DefaultHookRetryMax returns the configured default retry count for new
// webhooks, clamped to the effective cap.
func DefaultHookRetryMax() int {
	if conf.Webhook.RetryMax < 0 {
		return 0
	}
	if conf.Webhook.RetryMax > EffectiveHookRetryMaxLimit() {
		return EffectiveHookRetryMaxLimit()
	}
	return conf.Webhook.RetryMax
}

// ErrHookTaskRedeliveryInProgress is returned by ClaimRedelivery when the
// delivery already has an unprocessed redelivery or an attempt in flight, so
// a repeated click must not start another cycle.
var ErrHookTaskRedeliveryInProgress = errors.New("a redelivery of this delivery is already queued or in progress")

// SanitizeHookFailure returns a short, safe description of why the latest
// attempt failed. It is the only failure text exposed by the queryable
// failure queue, so it must not contain the request payload, the signature,
// or the target URL query (which can carry a token, e.g., DingTalk).
func SanitizeHookFailure(t *HookTask) string {
	if t.ResponseInfo != nil && t.ResponseInfo.Status > 0 && !t.IsSucceed {
		reason := fmt.Sprintf("HTTP %d %s", t.ResponseInfo.Status, http.StatusText(t.ResponseInfo.Status))
		return truncateHookFailureReason(reason)
	}
	if t.deliveryErr != nil {
		return truncateHookFailureReason(sanitizeDeliveryError(t.deliveryErr))
	}
	return "delivery failed"
}

// sanitizeDeliveryError reduces a transport error to a safe summary. The
// *url.Error wraps the full request URL, including its query string, so the
// inner error is used instead.
func sanitizeDeliveryError(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "delivery timed out after " + hookHTTPTimeout().String()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "delivery timed out after " + hookHTTPTimeout().String()
	}

	msg := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, err.Error())
	return msg
}

func truncateHookFailureReason(reason string) string {
	reason = strings.TrimSpace(reason)
	runes := []rune(reason)
	if len(runes) <= maxHookFailureReasonLen {
		return reason
	}
	return string(runes[:maxHookFailureReasonLen]) + "..."
}

// nextHookTaskState applies the bounded retry plan after one attempt and
// mutates the task's lifecycle fields.
func nextHookTaskState(t *HookTask, now time.Time) HookTaskState {
	if t.IsSucceed {
		t.State = HookTaskStateSucceeded
		t.NextRetryAt = 0
		t.FailureReason = ""
		return HookTaskStateSucceeded
	}

	t.FailureReason = SanitizeHookFailure(t)
	if t.MaxAttempts > 1 && t.Attempts < t.MaxAttempts {
		t.State = HookTaskStateRetrying
		t.NextRetryAt = now.Add(hookRetryBackoff(t.Attempts)).UnixNano()
		return HookTaskStateRetrying
	}

	t.State = HookTaskStateFailed
	t.NextRetryAt = 0
	return HookTaskStateFailed
}

// ClaimRedelivery re-arms the delivery with given UUID of the webhook for one
// controlled manual redelivery. The conditional update makes concurrent
// requests compete for the same row, so a double click creates exactly one
// new attempt cycle. It returns ErrHookTaskNotExist when the delivery does
// not belong to the webhook, and ErrHookTaskRedeliveryInProgress when the
// row is already waiting for or running an attempt.
func (s *HookTasksStore) ClaimRedelivery(ctx context.Context, webhookID int64, uuid string, maxAttempts int) (*HookTask, error) {
	task, err := s.GetByUUID(ctx, webhookID, uuid)
	if err != nil {
		return nil, err
	}
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	// Only a row whose last attempt has been persisted (is_delivered = true)
	// can be re-armed. A row with is_delivered = false is already queued for
	// an immediate attempt, whether from a previous redelivery, a new event,
	// or the legacy trigger endpoint.
	res := s.db.WithContext(ctx).Model(new(HookTask)).
		Where("id = ? AND is_delivered = ?", task.ID, true).
		Updates(map[string]any{
			"is_delivered":   false,
			"is_succeed":     false,
			"state":          HookTaskStatePending,
			"attempts":       0,
			"max_attempts":   maxAttempts,
			"next_retry_at":  0,
			"failure_reason": "",
		})
	if res.Error != nil {
		return nil, errors.Wrap(res.Error, "claim hook task redelivery")
	}
	if res.RowsAffected == 0 {
		return nil, ErrHookTaskRedeliveryInProgress
	}

	task.IsDelivered = false
	task.IsSucceed = false
	task.State = HookTaskStatePending
	task.Attempts = 0
	task.MaxAttempts = maxAttempts
	task.NextRetryAt = 0
	task.FailureReason = ""
	return task, nil
}

// DeliverTask runs the next attempt of the delivery when its lifecycle is due.
// It claims the row with a conditional update before sending the request, so
// the queue consumer and the retry sweep can never deliver the same cycle
// twice, even when they hold stale copies of the row. It returns attempted
// false when another caller already owns the next attempt.
func (s *HookTasksStore) DeliverTask(ctx context.Context, logger *logx.Logger, webhooks *WebhooksStore, t *HookTask) (bool, error) {
	now := time.Now().UnixNano()
	claim := s.db.WithContext(ctx).Model(new(HookTask)).
		Where("id = ? AND state <> ? AND (is_delivered = ? OR (state = ? AND next_retry_at > 0 AND next_retry_at <= ?))",
			t.ID, HookTaskStateDelivering, false, HookTaskStateRetrying, now).
		Updates(map[string]any{
			"state":        HookTaskStateDelivering,
			"is_delivered": true,
			"attempts":     gorm.Expr("attempts + 1"),
		})
	if claim.Error != nil {
		return false, errors.Wrap(claim.Error, "claim hook task for delivery")
	}
	if claim.RowsAffected == 0 {
		return false, nil
	}

	t.State = HookTaskStateDelivering
	t.IsDelivered = true
	t.Attempts++

	t.deliver(ctx, logger, webhooks)
	next := nextHookTaskState(t, time.Now())

	if t.RequestInfo != nil {
		t.RequestContent = t.ToJSON(t.RequestInfo)
	}
	if t.ResponseInfo != nil {
		t.ResponseContent = t.ToJSON(t.ResponseInfo)
	}

	// The state guard discards the result when a controlled redelivery
	// re-armed the row while this attempt was in flight. The redelivery claim
	// moved the row out of Delivering, so this update matches nothing.
	res := s.db.WithContext(ctx).Model(new(HookTask)).
		Where("id = ? AND state = ?", t.ID, HookTaskStateDelivering).
		Updates(map[string]any{
			"is_succeed":       t.IsSucceed,
			"state":            next,
			"attempts":         t.Attempts,
			"max_attempts":     t.MaxAttempts,
			"next_retry_at":    t.NextRetryAt,
			"failure_reason":   t.FailureReason,
			"delivered":        t.Delivered,
			"request_content":  t.RequestContent,
			"response_content": t.ResponseContent,
		})
	if res.Error != nil {
		return true, errors.Wrap(res.Error, "save hook task delivery result")
	}
	if res.RowsAffected == 0 {
		logger.Debug("Hook task result discarded because a redelivery re-armed it", "hookTaskID", t.ID)
	}
	return true, nil
}

// listDue returns the deliveries that need an attempt now, of the given
// repository, or of all repositories when repoID is 0: rows waiting for an
// immediate attempt (is_delivered = false) and retries whose backoff has
// elapsed.
func (s *HookTasksStore) listDue(ctx context.Context, repoID int64, nowUnixNano int64) ([]*HookTask, error) {
	db := s.db.WithContext(ctx).Where(
		"(is_delivered = ? OR (state = ? AND next_retry_at > 0 AND next_retry_at <= ?))",
		false, HookTaskStateRetrying, nowUnixNano,
	)
	if repoID > 0 {
		db = db.Where("repo_id = ?", repoID)
	}
	var tasks []*HookTask
	return tasks, db.Order("id ASC").Find(&tasks).Error
}

// listDueRetryRepoIDs returns the distinct repository IDs that have a retry
// due, so the background sweep can wake the per-repository queue.
func (s *HookTasksStore) listDueRetryRepoIDs(ctx context.Context, nowUnixNano int64) ([]int64, error) {
	var repoIDs []int64
	err := s.db.WithContext(ctx).Model(new(HookTask)).
		Where("state = ? AND next_retry_at > 0 AND next_retry_at <= ?", HookTaskStateRetrying, nowUnixNano).
		Distinct().Pluck("repo_id", &repoIDs).Error
	return repoIDs, err
}

// RunRetrySweep delivers every task that is due now (pending rows and
// retries whose backoff has elapsed). The background worker drives delivery
// through the per-repository queue instead, while tests use this to drive the
// state machine directly.
func (s *HookTasksStore) RunRetrySweep(ctx context.Context, logger *logx.Logger, webhooks *WebhooksStore, now time.Time) (int, error) {
	tasks, err := s.listDue(ctx, 0, now.UnixNano())
	if err != nil {
		return 0, errors.Wrap(err, "list due hook retries")
	}
	delivered := 0
	for _, t := range tasks {
		attempted, err := s.DeliverTask(ctx, logger, webhooks, t)
		if err != nil {
			logger.Error("Failed to deliver due hook task", "hookTaskID", t.ID, "error", err)
			continue
		}
		if attempted {
			delivered++
		}
	}
	return delivered, nil
}

// HookFailure is the safe projection of a terminal failed delivery for the
// queryable failure queue. It deliberately omits the payload, signature and
// request or response bodies, which may carry event data or target secrets.
type HookFailure struct {
	ID            int64         `json:"id"`
	UUID          string        `json:"uuid"`
	HookID        int64         `json:"hookID"`
	RepoID        int64         `json:"repoID"`
	EventType     HookEventType `json:"eventType"`
	Attempts      int           `json:"attempts"`
	MaxAttempts   int           `json:"maxAttempts"`
	FailureReason string        `json:"failureReason"`
	FailedAt      int64         `json:"failedAt"`
	URL           string        `json:"url"`
}

// ListFailedByWebhook returns the terminal failed deliveries of the webhook
// with given ID, newest first, on the given page of the given size.
func (s *HookTasksStore) ListFailedByWebhook(ctx context.Context, webhookID int64, page, pageSize int) ([]*HookTask, error) {
	if page < 1 {
		page = 1
	}
	db := s.db.WithContext(ctx).
		Where("hook_id = ? AND state = ?", webhookID, HookTaskStateFailed).
		Order("id DESC")
	if pageSize > 0 {
		db = db.Limit(pageSize).Offset((page - 1) * pageSize)
	}
	var tasks []*HookTask
	return tasks, db.Find(&tasks).Error
}

// ListFailures returns the safe failure-queue projection of the terminal
// failed deliveries of the webhook with given ID, newest first. The URL has
// its user info and query stripped because the query can contain a token.
func (s *HookTasksStore) ListFailures(ctx context.Context, webhookID int64, page, pageSize int) ([]*HookFailure, error) {
	tasks, err := s.ListFailedByWebhook(ctx, webhookID, page, pageSize)
	if err != nil {
		return nil, err
	}
	failures := make([]*HookFailure, 0, len(tasks))
	for _, t := range tasks {
		failures = append(failures, &HookFailure{
			ID:            t.ID,
			UUID:          t.UUID,
			HookID:        t.HookID,
			RepoID:        t.RepoID,
			EventType:     t.EventType,
			Attempts:      t.Attempts,
			MaxAttempts:   t.MaxAttempts,
			FailureReason: t.FailureReason,
			FailedAt:      t.Delivered,
			URL:           RedactedHookURL(t.URL),
		})
	}
	return failures, nil
}

// RedactedHookURL returns the payload URL without user info or query string,
// so a URL that embeds a credential (e.g., a DingTalk access token) is not
// exposed in failure lists.
func RedactedHookURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}
