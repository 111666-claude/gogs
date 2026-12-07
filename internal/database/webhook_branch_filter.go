package database

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"gogs.io/gogs/internal/api/v1types"
	"gogs.io/gogs/internal/git"
)

const (
	// BranchFilterMaxPatterns bounds the number of patterns a webhook may
	// configure. The pattern list is finite by design, so a misconfiguration
	// cannot turn the filter into an unbounded matcher.
	BranchFilterMaxPatterns = 32
	// BranchFilterMaxPatternLength bounds the length in bytes of one pattern.
	BranchFilterMaxPatternLength = 256
)

// Reasons returned by ErrInvalidBranchFilterPattern, so callers can localize
// the message without interpreting the error text.
const (
	BranchFilterPatternTooMany     = "too_many"
	BranchFilterPatternTooLong     = "too_long"
	BranchFilterPatternInvalidChar = "invalid_char"
	BranchFilterPatternInvalidRef  = "invalid_ref"
	BranchFilterPatternNotHeads    = "not_heads"
)

// ErrInvalidBranchFilterPattern describes a branch ref pattern that cannot be
// accepted.
type ErrInvalidBranchFilterPattern struct {
	Pattern string
	Reason  string
}

func (e ErrInvalidBranchFilterPattern) Error() string {
	return fmt.Sprintf("invalid branch filter pattern %q: %s", e.Pattern, e.Reason)
}

// ParseBranchFilterPatterns splits a config value that carries several
// patterns separated by newlines or commas, trimming whitespace and dropping
// empty entries.
func ParseBranchFilterPatterns(text string) []string {
	parts := strings.FieldsFunc(text, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ','
	})
	patterns := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			patterns = append(patterns, part)
		}
	}
	return patterns
}

// NormalizeBranchFilterPatterns validates the given patterns and returns their
// canonical form, each matched against a complete server-produced
// refs/heads/... ref. A pattern may be a branch glob such as "release/*",
// which is scoped under refs/heads/, or a full ref glob such as
// "refs/heads/release/*". Empty entries are ignored.
func NormalizeBranchFilterPatterns(patterns []string) ([]string, error) {
	normalized := make([]string, 0, len(patterns))
	for _, raw := range patterns {
		pattern := strings.TrimSpace(raw)
		if pattern == "" {
			continue
		}
		if len(pattern) > BranchFilterMaxPatternLength {
			return nil, ErrInvalidBranchFilterPattern{Pattern: pattern, Reason: BranchFilterPatternTooLong}
		}
		canonical, err := canonicalBranchFilterPattern(pattern)
		if err != nil {
			return nil, err
		}
		normalized = append(normalized, canonical)
	}
	if len(normalized) > BranchFilterMaxPatterns {
		return nil, ErrInvalidBranchFilterPattern{Reason: BranchFilterPatternTooMany}
	}
	return normalized, nil
}

// canonicalBranchFilterPattern turns a user-supplied pattern into a full
// refs/heads/ glob and validates its grammar.
func canonicalBranchFilterPattern(pattern string) (string, error) {
	switch {
	case strings.HasPrefix(pattern, git.RefsHeads):
		body := pattern[len(git.RefsHeads):]
		if err := validateBranchGlobBody(body, pattern); err != nil {
			return "", err
		}
		return pattern, nil
	case strings.HasPrefix(pattern, "refs/"):
		return "", ErrInvalidBranchFilterPattern{Pattern: pattern, Reason: BranchFilterPatternNotHeads}
	default:
		if err := validateBranchGlobBody(pattern, pattern); err != nil {
			return "", err
		}
		return git.RefsHeads + pattern, nil
	}
}

// validateBranchGlobBody checks the branch portion of a pattern, which may
// contain the glob metacharacters "*" and "?".
func validateBranchGlobBody(body, original string) error {
	if body == "" {
		return ErrInvalidBranchFilterPattern{Pattern: original, Reason: BranchFilterPatternInvalidRef}
	}
	if strings.HasPrefix(body, "/") || strings.HasSuffix(body, "/") || strings.Contains(body, "//") {
		return ErrInvalidBranchFilterPattern{Pattern: original, Reason: BranchFilterPatternInvalidRef}
	}
	// Git reference names reject ".." and the "@{" sequence.
	if strings.Contains(body, "..") || strings.Contains(body, "@{") {
		return ErrInvalidBranchFilterPattern{Pattern: original, Reason: BranchFilterPatternInvalidRef}
	}
	for _, r := range body {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("-_.@/+*?", r):
		case r >= utf8.RuneSelf:
			// Accept Unicode branch names as literal characters.
		default:
			return ErrInvalidBranchFilterPattern{Pattern: original, Reason: BranchFilterPatternInvalidChar}
		}
	}
	return nil
}

// MatchBranchRef reports whether the complete branch ref, e.g.,
// "refs/heads/release/v1", matches any of the patterns. Patterns are
// canonicalized leniently, so raw branch globs work even when they were not
// normalized at write time.
func MatchBranchRef(patterns []string, fullRef string) bool {
	for _, pattern := range patterns {
		canonical := pattern
		if !strings.HasPrefix(canonical, "refs/") {
			canonical = git.RefsHeads + canonical
		}
		if globMatch(canonical, fullRef) {
			return true
		}
	}
	return false
}

// branchFullRef returns the complete refs/heads/... ref of an event when the
// event is a push or a create/delete of a branch. It returns ok=false for
// tags and for events that carry no branch ref, which keep the old behavior.
func branchFullRef(event HookEventType, p v1types.WebhookPayloader) (ref string, ok bool) {
	switch event {
	case HookEventTypePush:
		payload, ok := p.(*v1types.WebhookPushPayload)
		if !ok || !strings.HasPrefix(payload.Ref, git.RefsHeads) {
			return "", false
		}
		return payload.Ref, true
	case HookEventTypeCreate:
		payload, ok := p.(*v1types.WebhookCreatePayload)
		if !ok || payload.RefType != "branch" || payload.Ref == "" {
			return "", false
		}
		return git.RefsHeads + payload.Ref, true
	case HookEventTypeDelete:
		payload, ok := p.(*v1types.WebhookDeletePayload)
		if !ok || payload.RefType != "branch" || payload.Ref == "" {
			return "", false
		}
		return git.RefsHeads + payload.Ref, true
	default:
		return "", false
	}
}

// branchRefAllowed reports whether the optional branch ref filter lets the
// event through. A webhook without patterns keeps the old behavior for every
// event, and events without a branch ref are never filtered.
func (w *Webhook) branchRefAllowed(event HookEventType, p v1types.WebhookPayloader) bool {
	if len(w.BranchFilter) == 0 {
		return true
	}
	ref, ok := branchFullRef(event, p)
	if !ok {
		return true
	}
	return MatchBranchRef(w.BranchFilter, ref)
}

// globToken is one element of a glob pattern.
type globToken struct {
	kind globTokenKind
	r    rune
}

type globTokenKind int

const (
	globLiteral globTokenKind = iota
	globQuestion
	// globStar is a single "*", matching any run of characters except "/".
	globStar
	// globSuperStar is a run of at least two "*", matching any run including
	// "/".
	globSuperStar
)

// globMatch reports whether the glob pattern matches the name. "*" does not
// cross path separators, "?" matches one character except "/", and "**" does.
func globMatch(pattern, name string) bool {
	tokens := make([]globToken, 0, len(pattern))
	runCount := 0
	flushStars := func() {
		if runCount == 0 {
			return
		}
		if runCount == 1 {
			tokens = append(tokens, globToken{kind: globStar})
		} else {
			tokens = append(tokens, globToken{kind: globSuperStar})
		}
		runCount = 0
	}
	for _, r := range pattern {
		switch r {
		case '*':
			runCount++
		case '?':
			flushStars()
			tokens = append(tokens, globToken{kind: globQuestion})
		default:
			flushStars()
			tokens = append(tokens, globToken{kind: globLiteral, r: r})
		}
	}
	flushStars()

	nameRunes := []rune(name)
	n := len(nameRunes)
	// dp[j] means the tokens processed so far match the first j runes of name.
	dp := make([]bool, n+1)
	dp[0] = true
	for _, token := range tokens {
		next := make([]bool, n+1)
		for j := 0; j <= n; j++ {
			if !dp[j] {
				continue
			}
			switch token.kind {
			case globLiteral:
				if j < n && nameRunes[j] == token.r {
					next[j+1] = true
				}
			case globQuestion:
				if j < n && nameRunes[j] != '/' {
					next[j+1] = true
				}
			case globStar:
				// Match zero runes.
				next[j] = true
				for k := j; k < n && nameRunes[k] != '/'; k++ {
					next[k+1] = true
				}
			case globSuperStar:
				for k := j; k <= n; k++ {
					next[k] = true
				}
			}
		}
		dp = next
	}
	return dp[n]
}
