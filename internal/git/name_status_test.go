package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseNameStatusZ(t *testing.T) {
	// NUL-separated records as `git diff --name-status -z` emits them,
	// including a scored rename with spaces and non-ASCII bytes.
	stdout := []byte("M\x00Home.md\x00D\x00Old Name.md\x00R08\x00Old Name.md\x00New Página.md\x00A\x00image (1).png\x00")
	entries, err := parseNameStatusZ(stdout)
	require.NoError(t, err)
	require.Len(t, entries, 4)

	assert.Equal(t, NameStatusEntry{Status: "M", Path: "Home.md"}, entries[0])
	assert.Equal(t, NameStatusEntry{Status: "D", Path: "Old Name.md"}, entries[1])
	assert.Equal(t, NameStatusEntry{
		Status:     "R",
		Path:       "New Página.md",
		OldPath:    "Old Name.md",
		Similarity: 8,
	}, entries[2])
	assert.Equal(t, NameStatusEntry{Status: "A", Path: "image (1).png"}, entries[3])
}

func TestParseNameStatusZMalformed(t *testing.T) {
	// A rename record with only its old path and no terminating NUL is short.
	_, err := parseNameStatusZ([]byte("R100\x00only-old"))
	assert.Error(t, err)

	// A plain record with an empty path token parses without a panic.
	entries, err := parseNameStatusZ([]byte("M\x00"))
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}
