package database

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeBranchFilterPatterns(t *testing.T) {
	t.Parallel()

	t.Run("empty disables filtering", func(t *testing.T) {
		t.Parallel()
		patterns, err := NormalizeBranchFilterPatterns(nil)
		require.NoError(t, err)
		assert.Empty(t, patterns)

		patterns, err = NormalizeBranchFilterPatterns([]string{"  ", "", "\n"})
		require.NoError(t, err)
		assert.Empty(t, patterns)
	})

	t.Run("branch globs are scoped to refs heads", func(t *testing.T) {
		t.Parallel()
		patterns, err := NormalizeBranchFilterPatterns([]string{"release/*", "main", " release/v? ", "feature/x-1_2"})
		require.NoError(t, err)
		assert.Equal(t, []string{
			"refs/heads/release/*",
			"refs/heads/main",
			"refs/heads/release/v?",
			"refs/heads/feature/x-1_2",
		}, patterns)
	})

	t.Run("full refs heads globs are kept", func(t *testing.T) {
		t.Parallel()
		patterns, err := NormalizeBranchFilterPatterns([]string{"refs/heads/release/*", "refs/heads/main"})
		require.NoError(t, err)
		assert.Equal(t, []string{"refs/heads/release/*", "refs/heads/main"}, patterns)
	})

	for _, tc := range []struct {
		name     string
		patterns []string
		reason   string
	}{
		{name: "too many", patterns: repeatPattern("release/*", BranchFilterMaxPatterns+1), reason: BranchFilterPatternTooMany},
		{name: "too long", patterns: []string{"refs/heads/" + strings.Repeat("a", BranchFilterMaxPatternLength+1)}, reason: BranchFilterPatternTooLong},
		{name: "tags prefix", patterns: []string{"refs/tags/v1.*"}, reason: BranchFilterPatternNotHeads},
		{name: "other refs prefix", patterns: []string{"refs/pull/123/head"}, reason: BranchFilterPatternNotHeads},
		{name: "empty branch", patterns: []string{"refs/heads/"}, reason: BranchFilterPatternInvalidRef},
		{name: "leading slash", patterns: []string{"/release/*"}, reason: BranchFilterPatternInvalidRef},
		{name: "trailing slash", patterns: []string{"release/"}, reason: BranchFilterPatternInvalidRef},
		{name: "consecutive slashes", patterns: []string{"release//v1"}, reason: BranchFilterPatternInvalidRef},
		{name: "double dot", patterns: []string{"release/..evil"}, reason: BranchFilterPatternInvalidRef},
		{name: "at brace", patterns: []string{"release/@{x}"}, reason: BranchFilterPatternInvalidRef},
		{name: "space", patterns: []string{"release /v1"}, reason: BranchFilterPatternInvalidChar},
		{name: "colon", patterns: []string{"release:v1"}, reason: BranchFilterPatternInvalidChar},
		{name: "backslash", patterns: []string{`release\v1`}, reason: BranchFilterPatternInvalidChar},
		{name: "tilde", patterns: []string{"~release"}, reason: BranchFilterPatternInvalidChar},
		{name: "bracket class", patterns: []string{"release/[v]1"}, reason: BranchFilterPatternInvalidChar},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := NormalizeBranchFilterPatterns(tc.patterns)
			require.Error(t, err)
			var invalid ErrInvalidBranchFilterPattern
			require.ErrorAs(t, err, &invalid)
			assert.Equal(t, tc.reason, invalid.Reason)
		})
	}
}

func TestParseBranchFilterPatterns(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []string{"release/*", "main", "release/v2"},
		ParseBranchFilterPatterns("release/*\nmain\r\nrelease/v2"))
	assert.Equal(t, []string{"release/v1", "release/v2"},
		ParseBranchFilterPatterns("release/v1, release/v2"))
	assert.Empty(t, ParseBranchFilterPatterns("  \n , "))
}

func TestMatchBranchRef(t *testing.T) {
	t.Parallel()

	patterns := []string{"release/*"}
	for _, ref := range []string{
		"refs/heads/release/v1",
		"refs/heads/release/v2",
		"refs/heads/release/anything",
	} {
		assert.True(t, MatchBranchRef(patterns, ref), "expected match for %s", ref)
	}
	for _, ref := range []string{
		"refs/heads/main",
		"refs/heads/release",          // The star requires a segment after release/.
		"refs/heads/release/v1/extra", // "*" does not cross a slash.
		"refs/tags/release/v1",
		"release/v1",
	} {
		assert.False(t, MatchBranchRef(patterns, ref), "expected no match for %s", ref)
	}

	// Full-ref patterns are the canonical stored form.
	assert.True(t, MatchBranchRef([]string{"refs/heads/release/*"}, "refs/heads/release/v1"))
	// A question mark matches one character except a slash.
	assert.True(t, MatchBranchRef([]string{"refs/heads/release/v?"}, "refs/heads/release/v1"))
	assert.False(t, MatchBranchRef([]string{"refs/heads/release/v?"}, "refs/heads/release/v10"))
	// A run of two stars crosses slashes.
	assert.True(t, MatchBranchRef([]string{"refs/heads/release/**"}, "refs/heads/release/v1/x"))
	assert.False(t, MatchBranchRef([]string{"refs/heads/release/**"}, "refs/heads/release"))
	// Any pattern of the finite list matching wins.
	assert.True(t, MatchBranchRef([]string{"main", "refs/heads/release/*"}, "refs/heads/main"))
	assert.False(t, MatchBranchRef(nil, "refs/heads/main"))
	assert.False(t, MatchBranchRef([]string{}, "refs/heads/main"))
	// Unicode branch names are matched as literals.
	assert.True(t, MatchBranchRef([]string{"refs/heads/发布/*"}, "refs/heads/发布/v1"))
}

func TestGlobMatch(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		pattern string
		name    string
		want    bool
	}{
		{"main", "main", true},
		{"main", "master", false},
		{"release/*", "release/v1", true},
		{"release/*", "release/v1/x", false},
		{"release/*", "release/", true},
		{"release/v*", "release/v1", true},
		{"release/v*", "release/v", true},
		{"release/v*", "release/main", false},
		{"release/v?", "release/v1", true},
		{"release/v?", "release/v10", false},
		{"release/**", "release/v1/x", true},
		{"release/**", "release", false},
		{"release/**", "release/", true},
		{"feature/*/x", "feature/a/x", true},
		{"feature/*/x", "feature/a/b/x", false},
		{"feature/**/x", "feature/a/b/x", true},
		{"*", "main", true},
		{"*", "release/v1", false},
		{"**", "release/v1", true},
		{"", "", true},
		{"", "main", false},
	} {
		assert.Equal(t, tc.want, globMatch(tc.pattern, tc.name), "globMatch(%q, %q)", tc.pattern, tc.name)
	}
}

func repeatPattern(pattern string, n int) []string {
	patterns := make([]string, 0, n)
	for range n {
		patterns = append(patterns, pattern)
	}
	return patterns
}
