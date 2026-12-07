package git

import (
	"context"
	"strconv"
	"strings"

	"github.com/cockroachdb/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// NameStatusEntry is one path change in the name-status output of a commit or
// a diff between two commits.
type NameStatusEntry struct {
	// Status is the one-letter change status, e.g., "A", "M", "D", "R", or
	// "C".
	Status string
	// Path is the new path of the entry, or the only path for an added,
	// modified, or deleted file.
	Path string
	// OldPath is the previous path for a rename or copy.
	OldPath string
	// Similarity is the similarity percentage of a rename or copy, and zero
	// otherwise.
	Similarity int
}

// parseNameStatusZ parses the NUL-separated output of
// `git diff --name-status -z` or `git show --name-status -z`. Each record is
// a status token followed by one path, or by an old and a new path for a
// rename or copy. Using -z keeps paths with spaces or unusual bytes literal.
func parseNameStatusZ(stdout []byte) ([]NameStatusEntry, error) {
	tokens := strings.Split(string(stdout), "\x00")
	entries := make([]NameStatusEntry, 0, len(tokens)/2)
	for i := 0; i < len(tokens); {
		status := tokens[i]
		i++
		if status == "" {
			// The output ends with a NUL, so the final split token is empty.
			continue
		}

		letter := status[:1]
		entry := NameStatusEntry{Status: letter}
		if len(status) > 1 {
			if score, err := strconv.Atoi(status[1:]); err == nil {
				entry.Similarity = score
			}
		}

		switch letter {
		case "R", "C":
			if i+1 >= len(tokens) {
				return nil, errors.Newf("malformed name-status record %q: missing paths", status)
			}
			entry.OldPath = tokens[i]
			entry.Path = tokens[i+1]
			i += 2
		default:
			if i >= len(tokens) {
				return nil, errors.Newf("malformed name-status record %q: missing path", status)
			}
			entry.Path = tokens[i]
			i++
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// CommitNameStatus returns the path changes of the commit, which for a
// non-merge commit are the changes against its first parent.
func (r *Repository) CommitNameStatus(ctx context.Context, rev string) (_ []NameStatusEntry, err error) {
	ctx, span := tracer.Start(ctx, "git.Repository.CommitNameStatus", trace.WithAttributes(attribute.String("git.dir", r.path), attribute.String("git.revision", rev)))
	defer func() { endSpan(span, err) }()

	args := []string{"show", "--name-status", "-M", "-z", "--format=", "--end-of-options", rev}
	stdout, err := exec(ctx, r.path, args, nil)
	if err != nil {
		return nil, err
	}
	return parseNameStatusZ(stdout)
}
