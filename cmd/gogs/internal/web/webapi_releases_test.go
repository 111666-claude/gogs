package web

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"gogs.io/gogs/internal/database"
)

func TestMatchReplacements(t *testing.T) {
	attachment := func(id int64, name string) *database.Attachment {
		return &database.Attachment{ID: id, Name: name}
	}

	t.Run("same-named upload replaces", func(t *testing.T) {
		unlinked := []*database.Attachment{attachment(1, "app.bin"), attachment(2, "notes.txt")}
		added := []*database.Attachment{attachment(3, "app.bin")}
		replacedBy, removed := matchReplacements(unlinked, added)
		assert.Equal(t, map[int64]int64{1: 3}, replacedBy)
		assert.Equal(t, []*database.Attachment{attachment(2, "notes.txt")}, removed)
	})

	t.Run("nothing added", func(t *testing.T) {
		unlinked := []*database.Attachment{attachment(1, "app.bin")}
		replacedBy, removed := matchReplacements(unlinked, nil)
		assert.Empty(t, replacedBy)
		assert.Equal(t, unlinked, removed)
	})

	t.Run("different names are removed", func(t *testing.T) {
		unlinked := []*database.Attachment{attachment(1, "app.bin")}
		added := []*database.Attachment{attachment(2, "app.zip")}
		replacedBy, removed := matchReplacements(unlinked, added)
		assert.Empty(t, replacedBy)
		assert.Equal(t, unlinked, removed)
	})

	t.Run("an added attachment replaces at most one", func(t *testing.T) {
		unlinked := []*database.Attachment{attachment(1, "app.bin"), attachment(2, "app.bin")}
		added := []*database.Attachment{attachment(3, "app.bin")}
		replacedBy, removed := matchReplacements(unlinked, added)
		assert.Equal(t, map[int64]int64{1: 3}, replacedBy)
		assert.Equal(t, []*database.Attachment{attachment(2, "app.bin")}, removed)
	})
}
