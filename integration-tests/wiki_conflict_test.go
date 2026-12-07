package integrationtests

import (
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gogs.io/gogs/internal/database"
)

// wikiConflictBody is the 409 response of a stale wiki save.
type wikiConflictBody struct {
	Error    string `json:"error"`
	Revision string `json:"revision"`
	Name     string `json:"name"`
	Content  string `json:"content"`
	Deleted  bool   `json:"deleted"`
}

type wikiSourceBody struct {
	Name     string `json:"name"`
	Content  string `json:"content"`
	Revision string `json:"revision"`
}

type wikiSaveResult struct {
	Name string `json:"name"`
}

// TestWikiRevisionConflictRace drives the two-maintainer scenario over HTTP
// against the real server and wiki Git repository: two editors read the same
// revision, the first save wins, the stale save gets a 409 with the latest
// revision and mergeable content without creating a commit, and a rename race
// is resolved the same way. It also covers same-name creation, delete races,
// the no-revision compatibility policy, and unchanged wiki permissions.
func TestWikiRevisionConflictRace(t *testing.T) {
	owner := seedUser(t, CreateUserOptions{})
	editor := seedUser(t, CreateUserOptions{})
	intruder := seedUser(t, CreateUserOptions{})
	repo := seedRepository(t, owner.ID, CreateRepositoryOptions{Private: true})

	fullRepo, err := getRepositoryByName(t, owner.ID, repo.Name)
	require.NoError(t, err)
	require.NoError(t, database.Handle.Collaborations().Add(t.Context(), fullRepo, editor.ID))

	alice := authenticatedClient(t, owner)
	bob := authenticatedClient(t, editor)
	charlie := authenticatedClient(t, intruder)
	anonymous := newClient(t)

	api := repoCodeAPI(repo) + "/wiki"
	wikiPath := database.WikiPath(repo.Owner, repo.Name)

	wikiGit := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", wikiPath}, args...)...).CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		// Keep the output verbatim, including the trailing newline of a blob
		// shown with `git show`.
		return string(out)
	}
	wikiGitFails := func(args ...string) {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", wikiPath}, args...)...).CombinedOutput()
		require.Error(t, err, "expected git %v to fail: %s", args, out)
	}
	wikiSubjects := func() []string {
		lines := strings.Split(wikiGit("log", "--format=%s"), "\n")
		subjects := make([]string, 0, len(lines))
		for _, line := range lines {
			if line != "" {
				subjects = append(subjects, line)
			}
		}
		return subjects
	}
	decodeConflict := func(t *testing.T, body []byte) wikiConflictBody {
		t.Helper()
		var conflict wikiConflictBody
		require.NoError(t, json.Unmarshal(body, &conflict), "body: %s", body)
		require.NotEmpty(t, conflict.Revision)
		return conflict
	}

	// Both editors open the same Home page at the same revision.
	var created wikiSaveResult
	alice.doJSON(http.MethodPost, api, map[string]any{
		"title": "Home", "content": "base v1\n", "message": "wiki: initial Home",
	}, http.StatusCreated, &created)
	require.Equal(t, "Home", created.Name)

	var sourceA, sourceB wikiSourceBody
	alice.doJSON(http.MethodGet, api+"/source?page=Home", nil, http.StatusOK, &sourceA)
	bob.doJSON(http.MethodGet, api+"/source?page=Home", nil, http.StatusOK, &sourceB)
	require.Equal(t, "Home", sourceA.Name)
	require.Equal(t, "base v1\n", sourceA.Content)
	require.NotEmpty(t, sourceA.Revision)
	assert.Equal(t, sourceA.Revision, sourceB.Revision)
	baseRevision := sourceA.Revision
	t.Logf("base revision: %s", baseRevision)

	// Alice saves a body edit on the base revision and wins.
	alice.doJSON(http.MethodPatch, api, map[string]any{
		"oldTitle": "Home", "title": "Home", "content": "alice body edit\n",
		"message": "wiki: alice edits body", "revision": baseRevision,
	}, http.StatusOK, &created)

	// Bob saves the same page from the stale revision. The server refuses with
	// 409 and the current revision and body, and creates no commit.
	status, body := bob.do(http.MethodPatch, api, map[string]any{
		"oldTitle": "Home", "title": "Home", "content": "bob stale body\n",
		"message": "wiki: bob stale body", "revision": baseRevision,
	})
	require.Equal(t, http.StatusConflict, status, "response: %s", body)
	conflict := decodeConflict(t, body)
	assert.Equal(t, "Home", conflict.Name)
	assert.Equal(t, "alice body edit\n", conflict.Content)
	assert.False(t, conflict.Deleted)
	bodyRevision := conflict.Revision
	t.Logf("body race conflict revision: %s; latest content: %q", bodyRevision, conflict.Content)

	// Alice now renames Home to Welcome and changes the body, using the
	// revision the conflict response reported.
	alice.doJSON(http.MethodPatch, api, map[string]any{
		"oldTitle": "Home", "title": "Welcome", "content": "winner renamed body\n",
		"message": "wiki: alice renames Home to Welcome", "revision": bodyRevision,
	}, http.StatusOK, &created)
	require.Equal(t, "Welcome", created.Name)

	// Bob's stale save still names Home and is refused against the renamed
	// page. The conflict carries the new name and the winner's content.
	status, body = bob.do(http.MethodPatch, api, map[string]any{
		"oldTitle": "Home", "title": "Home", "content": "bob rename race body\n",
		"message": "wiki: bob rename race", "revision": baseRevision,
	})
	require.Equal(t, http.StatusConflict, status, "response: %s", body)
	renameConflict := decodeConflict(t, body)
	assert.Equal(t, "Welcome", renameConflict.Name)
	assert.Equal(t, "winner renamed body\n", renameConflict.Content)
	assert.False(t, renameConflict.Deleted)
	renameRevision := renameConflict.Revision
	t.Logf("rename race conflict: name=%q revision=%s content=%q", renameConflict.Name, renameRevision, renameConflict.Content)

	// The final Git history contains only Alice's three commits, in reverse
	// chronological order, and the loser's messages are absent.
	assert.Equal(t, []string{
		"wiki: alice renames Home to Welcome",
		"wiki: alice edits body",
		"wiki: initial Home",
	}, wikiSubjects())
	assert.Equal(t, "winner renamed body\n", wikiGit("show", "HEAD:Welcome.md"))
	wikiGitFails("cat-file", "-e", "HEAD:Home.md")

	// A concurrent create of an existing name is an atomic same-name conflict
	// with the existing page untouched.
	alice.doJSON(http.MethodPost, api, map[string]any{
		"title": "Shared", "content": "shared by alice\n", "message": "wiki: create Shared",
	}, http.StatusCreated, &created)
	status, body = bob.do(http.MethodPost, api, map[string]any{
		"title": "Shared", "content": "shared by bob\n", "message": "wiki: create Shared again",
	})
	require.Equal(t, http.StatusUnprocessableEntity, status, "response: %s", body)
	var fieldErrors struct {
		Fields map[string]string `json:"fields"`
	}
	require.NoError(t, json.Unmarshal(body, &fieldErrors))
	assert.NotEmpty(t, fieldErrors.Fields["title"])
	assert.Equal(t, "shared by alice\n", wikiGit("show", "HEAD:Shared.md"))
	assert.Equal(t, 1, strings.Count(wikiGit("log", "--format=%s", "--", "Shared.md"), "wiki: create Shared"))

	// Delete race: both editors hold the fresh Welcome revision; Alice deletes
	// it, Bob's stale delete gets a deleted conflict and no extra commit.
	bob.doJSON(http.MethodGet, api+"/source?page=Welcome", nil, http.StatusOK, &sourceB)
	require.Equal(t, renameRevision, sourceB.Revision) // The source revision is the rename commit.
	status, body = alice.do(http.MethodDelete, api+"?page=Welcome&revision="+sourceB.Revision, map[string]any{})
	require.Equal(t, http.StatusNoContent, status, "response: %s", body)
	status, body = bob.do(http.MethodDelete, api+"?page=Welcome&revision="+sourceB.Revision, map[string]any{})
	require.Equal(t, http.StatusConflict, status, "response: %s", body)
	deleteConflict := decodeConflict(t, body)
	assert.True(t, deleteConflict.Deleted)
	assert.Equal(t, "Welcome", deleteConflict.Name)
	assert.Equal(t, 1, strings.Count(wikiGit("log", "--format=%s"), "Delete page 'Welcome'"))
	wikiGitFails("cat-file", "-e", "HEAD:Welcome.md")

	// Compatibility policy: a client that sends no revision keeps the legacy
	// last-write-wins behavior and its save lands.
	alice.doJSON(http.MethodPost, api, map[string]any{
		"title": "Legacy", "content": "legacy v1\n", "message": "wiki: create Legacy",
	}, http.StatusCreated, &created)
	status, body = bob.do(http.MethodPatch, api, map[string]any{
		"oldTitle": "Legacy", "title": "Legacy", "content": "legacy client overwrite\n",
		"message": "wiki: old client without revision",
	})
	require.Equal(t, http.StatusOK, status, "response: %s", body)
	assert.Equal(t, "legacy client overwrite\n", wikiGit("show", "HEAD:Legacy.md"))

	// Wiki permissions are unchanged: anonymous readers cannot reach the
	// authenticated source endpoint, and a non-collaborator gets the same
	// not-found answer on reads and writes as before.
	status, _ = anonymous.do(http.MethodGet, api+"/source?page=Legacy", nil)
	assert.Equal(t, http.StatusUnauthorized, status)
	status, body = charlie.do(http.MethodGet, api+"?page=Legacy", nil)
	assert.Equal(t, http.StatusNotFound, status, "response: %s", body)
	status, body = charlie.do(http.MethodPatch, api, map[string]any{
		"oldTitle": "Legacy", "title": "Legacy", "content": "intruder\n",
	})
	assert.Equal(t, http.StatusNotFound, status, "response: %s", body)
	status, body = charlie.do(http.MethodDelete, api+"?page=Legacy", map[string]any{})
	assert.Equal(t, http.StatusNotFound, status, "response: %s", body)

	t.Logf("final wiki history:\n%s", wikiGit("log", "--oneline"))
}
