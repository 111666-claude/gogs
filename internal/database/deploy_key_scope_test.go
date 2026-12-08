package database

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"unknwon.dev/x/logx"
)

const emptySHA = "0000000000000000000000000000000000000000"

func TestMatchBranchPattern(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		pattern string
		branch  string
		want    bool
	}{
		{"release/*", "release/x", true},
		{"release/*", "release/1.2", true},
		{"release/*", "release/a/b", true},
		{"release/*", "main", false},
		{"release/*", "release", false},
		{"release/*", "releases/x", false},
		{"main", "main", true},
		{"main", "main-v2", false},
		{"feature-?", "feature-a", true},
		{"feature-?", "feature-ab", false},
		{"*", "main", true},
		{"*", "release/x", true},
		{"release/v?.*", "release/v1.2", true},
		{"release/v?.*", "release/v12", false},
		{"Release/*", "release/x", false},
	} {
		t.Run(tc.pattern+"_"+tc.branch, func(t *testing.T) {
			assert.Equal(t, tc.want, MatchBranchPattern(tc.pattern, tc.branch))
		})
	}
}

func TestNormalizeBranchPatterns(t *testing.T) {
	t.Parallel()

	raw, err := NormalizeBranchPatterns([]string{" release/* ", "", "main", "release/*", "\trelease/x\t"})
	require.NoError(t, err)
	assert.Equal(t, "release/*\nmain\nrelease/x", raw)

	patterns := ParseBranchPatterns("release/*\r\nmain\n\n  hotfix/*  \n")
	assert.Equal(t, []string{"release/*", "main", "hotfix/*"}, patterns)

	_, err = NormalizeBranchPatterns([]string{"bad..pattern"})
	var patternErr ErrDeployKeyBranchPattern
	assert.ErrorAs(t, err, &patternErr)
}

func TestDeployKeyCheckRefUpdate(t *testing.T) {
	t.Parallel()

	key := &DeployKey{BranchPatterns: "release/*"}
	for _, tc := range []struct {
		name    string
		oldID   string
		newID   string
		refName string
		denial  DeployKeyRefDenial
	}{
		{name: "matching create", oldID: emptySHA, newID: "abc", refName: "refs/heads/release/x"},
		{name: "matching update", oldID: "abc", newID: "def", refName: "refs/heads/release/x"},
		{name: "main out of scope", oldID: "abc", newID: "def", refName: "refs/heads/main", denial: DeployKeyDeniedOutOfScope},
		{name: "tag out of scope", oldID: emptySHA, newID: "abc", refName: "refs/tags/v1", denial: DeployKeyDeniedOutOfScope},
		{name: "delete matching", oldID: "abc", newID: emptySHA, refName: "refs/heads/release/x", denial: DeployKeyDeniedDelete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			denial, message := key.CheckRefUpdate(tc.oldID, tc.newID, tc.refName)
			assert.Equal(t, tc.denial, denial)
			if tc.denial != "" {
				assert.NotEmpty(t, message)
			}
		})
	}

	readOnly := &DeployKey{}
	denial, _ := readOnly.CheckRefUpdate("abc", "def", "refs/heads/main")
	assert.Equal(t, DeployKeyDeniedOutOfScope, denial)
}

// TestDeployKeyBranchScopeStore covers persistence of the scope and that the
// scope is independent per repository-key relation, even when the public key
// is shared.
func TestDeployKeyBranchScopeStore(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	t.Parallel()

	ctx := context.Background()
	s := &DeployKeysStore{db: newTestDB(t, "DeployKeyBranchScopeStore")}
	setMockSSHForKeys(t)
	logger := logx.NewNoopLogger()

	content := newTestSSHKey(t)
	repoA := int64(1)
	repoB := int64(2)

	keyA, err := s.Add(ctx, logger, repoA, "release-bot", content, []string{"release/*"})
	require.NoError(t, err)
	require.True(t, keyA.HasBranchScope())
	assert.Equal(t, []string{"release/*"}, keyA.ScopePatterns())
	assert.True(t, keyA.MatchesBranchScope("release/x"))
	assert.False(t, keyA.MatchesBranchScope("main"))

	// The same public key in another repository keeps its own scope, here a
	// different pattern.
	keyB, err := s.Add(ctx, logger, repoB, "release-bot", content+" ci@example.com", []string{"main"})
	require.NoError(t, err)
	assert.Equal(t, keyA.KeyID, keyB.KeyID, "repositories share the public key")
	assert.Equal(t, []string{"main"}, keyB.ScopePatterns())
	assert.True(t, keyB.MatchesBranchScope("main"))
	assert.False(t, keyB.MatchesBranchScope("release/x"))

	// The stored rows are independent.
	gotA, err := s.GetByRepoAndKey(ctx, repoA, keyA.KeyID)
	require.NoError(t, err)
	assert.Equal(t, "release/*", gotA.BranchPatterns)
	gotB, err := s.GetByRepoAndKey(ctx, repoB, keyB.KeyID)
	require.NoError(t, err)
	assert.Equal(t, "main", gotB.BranchPatterns)

	// Updating the scope replaces it, and empty patterns remove the grant.
	updated, err := s.UpdateBranchPatterns(ctx, keyA.ID, []string{"release/v*", "release/*"})
	require.NoError(t, err)
	assert.Equal(t, []string{"release/v*", "release/*"}, updated.ScopePatterns())
	gotA, err = s.GetByID(ctx, keyA.ID)
	require.NoError(t, err)
	assert.Equal(t, "release/v*\nrelease/*", gotA.BranchPatterns)

	cleared, err := s.UpdateBranchPatterns(ctx, keyA.ID, nil)
	require.NoError(t, err)
	assert.False(t, cleared.HasBranchScope())

	// Invalid patterns are rejected without changing the stored scope.
	_, err = s.UpdateBranchPatterns(ctx, keyB.ID, []string{"bad..pattern"})
	var patternErr ErrDeployKeyBranchPattern
	assert.ErrorAs(t, err, &patternErr)
	gotB, err = s.GetByID(ctx, keyB.ID)
	require.NoError(t, err)
	assert.Equal(t, "main", gotB.BranchPatterns)
}
