package database

import (
	"fmt"
	"strings"

	"gogs.io/gogs/internal/git"
)

// DeployKeyRefDenial is the rule of a branch scope that refuses a reference
// update of a push authenticated by a deploy key.
type DeployKeyRefDenial string

const (
	// DeployKeyDeniedOutOfScope means the updated reference is not a branch that
	// matches any configured pattern.
	DeployKeyDeniedOutOfScope DeployKeyRefDenial = "out_of_scope"
	// DeployKeyDeniedDelete means the update deletes a branch the scope covers,
	// which is denied by default.
	DeployKeyDeniedDelete DeployKeyRefDenial = "delete"
)

// ErrDeployKeyBranchPattern is returned when a branch scope pattern is invalid.
type ErrDeployKeyBranchPattern struct {
	Pattern string
	Reason  string
}

func (err ErrDeployKeyBranchPattern) Error() string {
	return err.Reason
}

// NormalizeBranchPatterns validates the given branch patterns and returns them
// deduplicated, trimmed and joined with newlines for storage. An empty result
// means the deploy key has no branch scope and stays read-only.
func NormalizeBranchPatterns(patterns []string) (string, error) {
	normalized := make([]string, 0, len(patterns))
	seen := make(map[string]struct{}, len(patterns))
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		if err := ValidateBranchPattern(pattern); err != nil {
			return "", err
		}
		if _, ok := seen[pattern]; ok {
			continue
		}
		seen[pattern] = struct{}{}
		normalized = append(normalized, pattern)
	}
	return strings.Join(normalized, "\n"), nil
}

// ParseBranchPatterns returns the patterns stored in the newline-separated
// BranchPatterns field, trimmed and without empty entries.
func ParseBranchPatterns(raw string) []string {
	patterns := make([]string, 0)
	for _, pattern := range strings.FieldsFunc(raw, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if pattern = strings.TrimSpace(pattern); pattern != "" {
			patterns = append(patterns, pattern)
		}
	}
	return patterns
}

// ValidateBranchPattern checks that a branch scope pattern is usable as a glob
// over branch short names. The '*' and '?' characters are glob metacharacters,
// while the other forbidden Git ref characters are rejected.
func ValidateBranchPattern(pattern string) error {
	invalid := func(format string, args ...any) error {
		return ErrDeployKeyBranchPattern{Pattern: pattern, Reason: fmt.Sprintf(format, args...)}
	}
	if len(pattern) == 0 || len(pattern) > 255 {
		return invalid("branch pattern must be between 1 and 255 characters: %q", pattern)
	}
	if strings.ContainsAny(pattern, " \t\x00") || strings.ContainsAny(pattern, "~^:[]\\@") {
		return invalid("branch pattern contains invalid characters: %q", pattern)
	}
	if strings.Contains(pattern, "..") || strings.Contains(pattern, "@{") {
		return invalid("branch pattern contains an invalid sequence: %q", pattern)
	}
	if strings.HasPrefix(pattern, "/") || strings.HasSuffix(pattern, "/") || strings.Contains(pattern, "//") {
		return invalid("branch pattern must not start or end with a slash or contain a double slash: %q", pattern)
	}
	return nil
}

// MatchBranchPattern reports whether the branch short name matches the glob
// pattern. Unlike path.Match, '*' matches any sequence of characters, including
// slashes, so "release/*" matches both "release/x" and "release/a/b".
func MatchBranchPattern(pattern, branch string) bool {
	pi, bi := 0, 0
	star := -1
	starMatch := 0
	for bi < len(branch) {
		switch {
		case pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == branch[bi]):
			pi++
			bi++
		case pi < len(pattern) && pattern[pi] == '*':
			star = pi
			starMatch = bi
			pi++
		case star != -1:
			pi = star + 1
			starMatch++
			bi = starMatch
		default:
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

// ScopePatterns returns the configured branch patterns of the deploy key.
func (k *DeployKey) ScopePatterns() []string {
	return ParseBranchPatterns(k.BranchPatterns)
}

// HasBranchScope reports whether the deploy key has at least one branch pattern,
// which is the optional write grant.
func (k *DeployKey) HasBranchScope() bool {
	return len(k.ScopePatterns()) > 0
}

// MatchesBranchScope reports whether the branch short name matches one of the
// configured patterns.
func (k *DeployKey) MatchesBranchScope(branch string) bool {
	for _, pattern := range k.ScopePatterns() {
		if MatchBranchPattern(pattern, branch) {
			return true
		}
	}
	return false
}

// CheckRefUpdate enforces the branch scope of a scoped deploy key on one
// reference update of a receive. It returns an empty denial when the ref is
// within scope and the update is not a deletion. Force pushes are detected by
// the caller because they need to inspect the repository.
func (k *DeployKey) CheckRefUpdate(oldID, newID, refName string) (DeployKeyRefDenial, string) {
	branch, isBranch := strings.CutPrefix(refName, git.RefsHeads)
	if !isBranch {
		return DeployKeyDeniedOutOfScope, fmt.Sprintf(
			"Ref '%s' is not a branch covered by the branch scope of this deploy key",
			refName,
		)
	}
	if !k.MatchesBranchScope(branch) {
		return DeployKeyDeniedOutOfScope, fmt.Sprintf(
			"Branch '%s' is outside the branch scope of this deploy key", branch,
		)
	}
	if git.IsEmptyID(newID) {
		return DeployKeyDeniedDelete, fmt.Sprintf(
			"Branch '%s' cannot be deleted with a scoped deploy key", branch,
		)
	}
	return "", ""
}
