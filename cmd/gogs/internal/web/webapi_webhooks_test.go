package web

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gogs.io/gogs/internal/database"
	"gogs.io/gogs/internal/i18n"
)

func TestValidateWebhookURL(t *testing.T) {
	l := i18n.Locale{Lang: "en-US"}
	tests := []struct {
		name       string
		url        string
		wantStatus int
	}{
		{name: "public address", url: "https://www.google.com", wantStatus: http.StatusOK},
		{name: "local address", url: "http://localhost:3306", wantStatus: http.StatusForbidden},
		{name: "loopback address", url: "http://127.0.0.1:8080/hook", wantStatus: http.StatusForbidden},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status, _ := validateWebhookURL(l, test.url)
			assert.Equal(t, test.wantStatus, status)
		})
	}
}

func TestToWebhookDeliveryRetryFields(t *testing.T) {
	lastAttempt := time.Unix(0, 1_700_000_000_000_000_000)
	nextRetry := time.Unix(0, 1_700_000_060_000_000_000)

	retrying := &database.HookTask{
		UUID:          "retrying-uuid",
		State:         database.HookTaskStateRetrying,
		IsDelivered:   true,
		IsSucceed:     false,
		Attempts:      1,
		MaxAttempts:   3,
		NextRetryAt:   nextRetry.UnixNano(),
		FailureReason: "HTTP 503 Service Unavailable",
		Delivered:     lastAttempt.UnixNano(),
		ResponseInfo:  &database.HookResponse{Status: 503},
	}
	d := toWebhookDelivery(retrying)
	assert.Equal(t, "retrying", d.State)
	assert.Equal(t, 1, d.Attempts)
	assert.Equal(t, 3, d.MaxAttempts)
	require.NotNil(t, d.DeliveredAt)
	assert.Equal(t, lastAttempt, *d.DeliveredAt)
	require.NotNil(t, d.NextRetryAt)
	assert.Equal(t, nextRetry, *d.NextRetryAt)
	assert.Equal(t, "HTTP 503 Service Unavailable", d.FailureReason)

	// An attempt in flight must not look like a completed delivery even though
	// the previous attempt timestamp is still stored on the row.
	delivering := &database.HookTask{
		UUID:        "delivering-uuid",
		State:       database.HookTaskStateDelivering,
		IsDelivered: true,
		Attempts:    2,
		MaxAttempts: 3,
		Delivered:   lastAttempt.UnixNano(),
	}
	d = toWebhookDelivery(delivering)
	assert.Equal(t, "delivering", d.State)
	assert.Nil(t, d.DeliveredAt)
	assert.Nil(t, d.NextRetryAt)

	// A re-armed redelivery is pending and has no delivery timestamp.
	pending := &database.HookTask{UUID: "pending-uuid", State: database.HookTaskStatePending, IsDelivered: false}
	d = toWebhookDelivery(pending)
	assert.Equal(t, "pending", d.State)
	assert.Nil(t, d.DeliveredAt)
}

func TestToWebhookFailureHasNoSecretFields(t *testing.T) {
	failedAt := time.Unix(0, 1_700_000_000_000_000_000)
	failure := toWebhookFailure(&database.HookFailure{
		ID:            7,
		UUID:          "dead-letter-uuid",
		HookID:        3,
		RepoID:        1,
		EventType:     database.HookEventTypePush,
		Attempts:      3,
		MaxAttempts:   3,
		FailureReason: "HTTP 503 Service Unavailable",
		FailedAt:      failedAt.UnixNano(),
		URL:           "https://hooks.example.com/hook",
	})

	raw, err := json.Marshal(failure)
	require.NoError(t, err)
	var keys map[string]any
	require.NoError(t, json.Unmarshal(raw, &keys))
	assert.ElementsMatch(t, []string{
		"uuid", "eventType", "attempts", "maxAttempts", "failureReason", "failedAt", "url",
	}, mapsKeys(keys))

	// The safe projection type has no payload, signature, header or body
	// fields at all, so event data and secrets cannot reach the error list.
	assert.NotContains(t, string(raw), "payload")
	assert.NotContains(t, string(raw), "signature")
	assert.NotContains(t, string(raw), "secret")
}

func mapsKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
