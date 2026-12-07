package web

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebhookBranchFilterUnmarshalJSON(t *testing.T) {
	t.Parallel()

	t.Run("array of patterns", func(t *testing.T) {
		t.Parallel()
		var req webhookRequest
		require.NoError(t, json.Unmarshal([]byte(`{"branchFilter":["release/*","main"]}`), &req))
		assert.Equal(t, webhookBranchFilter([]string{"release/*", "main"}), req.BranchFilter)
	})

	t.Run("newline separated string", func(t *testing.T) {
		t.Parallel()
		var req webhookRequest
		require.NoError(t, json.Unmarshal([]byte(`{"branchFilter":"release/v1\nrelease/v2"}`), &req))
		assert.Equal(t, webhookBranchFilter([]string{"release/v1", "release/v2"}), req.BranchFilter)
	})

	t.Run("comma separated string", func(t *testing.T) {
		t.Parallel()
		var req webhookRequest
		require.NoError(t, json.Unmarshal([]byte(`{"branchFilter":"release/v1, release/v2"}`), &req))
		assert.Equal(t, webhookBranchFilter([]string{"release/v1", "release/v2"}), req.BranchFilter)
	})

	t.Run("absent or null stays empty", func(t *testing.T) {
		t.Parallel()
		var req webhookRequest
		require.NoError(t, json.Unmarshal([]byte(`{}`), &req))
		assert.Empty(t, req.BranchFilter)
		require.NoError(t, json.Unmarshal([]byte(`{"branchFilter":null}`), &req))
		assert.Empty(t, req.BranchFilter)
	})

	t.Run("wrong type is an error", func(t *testing.T) {
		t.Parallel()
		var req webhookRequest
		assert.Error(t, json.Unmarshal([]byte(`{"branchFilter":42}`), &req))
	})
}

func TestWebhookBranchFilterMarshalJSON(t *testing.T) {
	t.Parallel()

	b, err := json.Marshal(webhookRequest{})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"branchFilter":[]`)

	b, err = json.Marshal(webhookRequest{BranchFilter: webhookBranchFilter([]string{"release/*"})})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"branchFilter":["release/*"]`)
}
