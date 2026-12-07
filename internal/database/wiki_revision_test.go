package database

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gogs.io/gogs/internal/conf"
	"gogs.io/gogs/internal/git"
)

// newWikiRevisionTestRepo builds a repository record whose wiki path lives in
// a temporary configuration root, with no database involved.
func newWikiRevisionTestRepo(t *testing.T, id int64, name string) (*Repository, *User, *User, string) {
	t.Helper()

	root := t.TempDir()
	conf.SetMockRepository(t, conf.RepositoryOpts{Root: filepath.Join(root, "repositories")})
	conf.SetMockServer(t, conf.ServerOpts{AppDataPath: filepath.Join(root, "data")})
	gitConfig := filepath.Join(root, "gitconfig")
	require.NoError(t, os.WriteFile(gitConfig, nil, 0o600))
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)

	owner := &User{ID: 1, Name: "alice", Email: "alice@example.com"}
	editor := &User{ID: 2, Name: "bob", Email: "bob@example.com"}
	repo := &Repository{ID: id, Name: name, Owner: owner}
	return repo, owner, editor, repo.WikiPath()
}

func wikiTestBranchCommit(t *testing.T, ctx context.Context, wikiPath string) (*git.Repository, string, *git.Commit) {
	t.Helper()
	wikiRepo, err := git.Open(wikiPath)
	require.NoError(t, err)
	branch := WikiBranch(ctx, wikiPath)
	commit, err := wikiRepo.BranchCommit(ctx, branch)
	require.NoError(t, err)
	return wikiRepo, branch, commit
}

func wikiTestRevision(t *testing.T, ctx context.Context, wikiPath, page string) string {
	t.Helper()
	wikiRepo, _, commit := wikiTestBranchCommit(t, ctx, wikiPath)
	revision, err := wikiPageRevision(ctx, wikiRepo, commit, CleanWikiPageName(page)+".md")
	require.NoError(t, err)
	require.NotEmpty(t, revision)
	return revision
}

func wikiTestContent(t *testing.T, ctx context.Context, wikiPath, page string) string {
	t.Helper()
	_, _, commit := wikiTestBranchCommit(t, ctx, wikiPath)
	content, err := wikiPageContent(ctx, commit, CleanWikiPageName(page)+".md")
	require.NoError(t, err)
	return content
}

func wikiTestLogSubjects(t *testing.T, ctx context.Context, wikiPath string) []string {
	t.Helper()
	wikiRepo, branch, _ := wikiTestBranchCommit(t, ctx, wikiPath)
	commits, err := wikiRepo.Log(ctx, git.RefsHeads+branch, git.LogOptions{})
	require.NoError(t, err)
	subjects := make([]string, 0, len(commits))
	for _, commit := range commits {
		subjects = append(subjects, strings.TrimSpace(commit.Message))
	}
	return subjects
}

func wikiTestFileExists(t *testing.T, ctx context.Context, wikiPath, page string) bool {
	t.Helper()
	_, _, commit := wikiTestBranchCommit(t, ctx, wikiPath)
	entry, err := treeEntry(ctx, commit, CleanWikiPageName(page)+".md")
	require.NoError(t, err)
	return entry != nil && !entry.IsTree()
}

// TestWikiRevisionBodyRace verifies the two-editor overwrite scenario: the
// second save based on a stale revision is refused with the current revision
// and body, and creates no commit.
func TestWikiRevisionBodyRace(t *testing.T) {
	ctx := t.Context()
	repo, alice, bob, wikiPath := newWikiRevisionTestRepo(t, 2001, "body-race")

	require.NoError(t, repo.AddWikiPage(ctx, alice, "Home", "base v1\n", "initial page"))
	baseRevision := wikiTestRevision(t, ctx, wikiPath, "Home")

	require.NoError(t, repo.EditWikiPage(ctx, alice, "Home", "Home", "alice body\n", "alice edits body", baseRevision))
	currentRevision := wikiTestRevision(t, ctx, wikiPath, "Home")
	require.NotEqual(t, baseRevision, currentRevision)

	err := repo.EditWikiPage(ctx, bob, "Home", "Home", "bob body\n", "bob edits body", baseRevision)
	conflict, ok := IsErrWikiRevisionConflict(err)
	require.True(t, ok, "expected revision conflict, got: %v", err)
	assert.Equal(t, currentRevision, conflict.Revision)
	assert.Equal(t, "Home", conflict.Name)
	assert.Equal(t, "alice body\n", conflict.Content)
	assert.False(t, conflict.Deleted)

	subjects := wikiTestLogSubjects(t, ctx, wikiPath)
	assert.Equal(t, []string{"alice edits body", "initial page"}, subjects)
	assert.Equal(t, "alice body\n", wikiTestContent(t, ctx, wikiPath, "Home"))
}

// TestWikiRevisionRenameRace verifies the rename race: the winner renames the
// page and changes its body, the stale loser is told the new name and body,
// and the loser creates no commit or file.
func TestWikiRevisionRenameRace(t *testing.T) {
	ctx := t.Context()
	repo, alice, bob, wikiPath := newWikiRevisionTestRepo(t, 2002, "rename-race")

	require.NoError(t, repo.AddWikiPage(ctx, alice, "Home", "base v1\n", "initial page"))
	baseRevision := wikiTestRevision(t, ctx, wikiPath, "Home")

	require.NoError(t, repo.EditWikiPage(ctx, alice, "Home", "Welcome", "winner renamed body\n", "alice renames page", baseRevision))
	renamedRevision := wikiTestRevision(t, ctx, wikiPath, "Welcome")
	require.NotEqual(t, baseRevision, renamedRevision)
	require.False(t, wikiTestFileExists(t, ctx, wikiPath, "Home"))
	require.True(t, wikiTestFileExists(t, ctx, wikiPath, "Welcome"))

	// Bob still has the revision of Home and saves the body without a rename.
	err := repo.EditWikiPage(ctx, bob, "Home", "Home", "loser body that must not land\n", "bob overwrites rename", baseRevision)
	conflict, ok := IsErrWikiRevisionConflict(err)
	require.True(t, ok, "expected revision conflict, got: %v", err)
	assert.Equal(t, renamedRevision, conflict.Revision)
	assert.Equal(t, "Welcome", conflict.Name)
	assert.Equal(t, "winner renamed body\n", conflict.Content)
	assert.False(t, conflict.Deleted)

	subjects := wikiTestLogSubjects(t, ctx, wikiPath)
	assert.Equal(t, []string{"alice renames page", "initial page"}, subjects)
	assert.Equal(t, "winner renamed body\n", wikiTestContent(t, ctx, wikiPath, "Welcome"))
	assert.False(t, wikiTestFileExists(t, ctx, wikiPath, "Home"))
}

// TestWikiRevisionCompatibilityAndLifecycle covers the explicit no-revision
// compatibility policy, same-name conflicts on create and rename target, and
// revision conflicts on delete.
func TestWikiRevisionCompatibilityAndLifecycle(t *testing.T) {
	ctx := t.Context()
	repo, alice, bob, wikiPath := newWikiRevisionTestRepo(t, 2003, "lifecycle")

	require.NoError(t, repo.AddWikiPage(ctx, alice, "Dup", "first body\n", "create dup"))
	err := repo.AddWikiPage(ctx, bob, "Dup", "second body\n", "create dup again")
	require.True(t, IsErrWikiAlreadyExist(err), "expected already-exist, got: %v", err)
	assert.Equal(t, []string{"create dup"}, wikiTestLogSubjects(t, ctx, wikiPath))
	assert.Equal(t, "first body\n", wikiTestContent(t, ctx, wikiPath, "Dup"))

	// An old client that omits the revision keeps the legacy last-write-wins
	// behavior and its save lands.
	require.NoError(t, repo.EditWikiPage(ctx, bob, "Dup", "Dup", "legacy overwrite\n", "old client save", ""))
	assert.Equal(t, "legacy overwrite\n", wikiTestContent(t, ctx, wikiPath, "Dup"))

	require.NoError(t, repo.AddWikiPage(ctx, alice, "Target", "target body\n", "create target"))
	dupRevision := wikiTestRevision(t, ctx, wikiPath, "Dup")
	targetRevision := wikiTestRevision(t, ctx, wikiPath, "Target")

	// Renaming onto an existing name is still a same-name conflict, and no
	// commit is created.
	err = repo.EditWikiPage(ctx, alice, "Dup", "Target", "colliding rename\n", "rename onto target", dupRevision)
	require.True(t, IsErrWikiAlreadyExist(err), "expected already-exist, got: %v", err)
	assert.True(t, wikiTestFileExists(t, ctx, wikiPath, "Dup"))
	assert.Equal(t, "target body\n", wikiTestContent(t, ctx, wikiPath, "Target"))

	// A delete based on a stale revision conflicts and leaves the page.
	err = repo.DeleteWikiPage(ctx, bob, "Target", dupRevision)
	conflict, ok := IsErrWikiRevisionConflict(err)
	require.True(t, ok, "expected revision conflict, got: %v", err)
	assert.Equal(t, targetRevision, conflict.Revision)
	assert.Equal(t, "Target", conflict.Name)
	assert.Equal(t, "target body\n", conflict.Content)
	assert.False(t, conflict.Deleted)
	assert.True(t, wikiTestFileExists(t, ctx, wikiPath, "Target"))

	// The current delete succeeds.
	require.NoError(t, repo.DeleteWikiPage(ctx, alice, "Target", targetRevision))
	assert.False(t, wikiTestFileExists(t, ctx, wikiPath, "Target"))

	// Deleting again with the old revision reports the page as deleted rather
	// than creating another commit.
	err = repo.DeleteWikiPage(ctx, bob, "Target", targetRevision)
	conflict, ok = IsErrWikiRevisionConflict(err)
	require.True(t, ok, "expected deleted conflict, got: %v", err)
	assert.True(t, conflict.Deleted)
	assert.Equal(t, "Target", conflict.Name)

	// A delete without a revision keeps the legacy behavior.
	require.NoError(t, repo.DeleteWikiPage(ctx, alice, "Dup", ""))
	assert.False(t, wikiTestFileExists(t, ctx, wikiPath, "Dup"))
}

// TestWikiRevisionRenameChain verifies that a stale save based on the original
// name follows a chain of two renames to the surviving page and returns its
// current name, revision, and content.
func TestWikiRevisionRenameChain(t *testing.T) {
	ctx := t.Context()
	repo, alice, bob, wikiPath := newWikiRevisionTestRepo(t, 2004, "rename-chain")

	require.NoError(t, repo.AddWikiPage(ctx, alice, "Home", "chain base\n", "initial page"))
	baseRevision := wikiTestRevision(t, ctx, wikiPath, "Home")

	require.NoError(t, repo.EditWikiPage(ctx, alice, "Home", "Welcome", "hop one body\n", "rename home to welcome", baseRevision))
	welcomeRevision := wikiTestRevision(t, ctx, wikiPath, "Welcome")
	require.NoError(t, repo.EditWikiPage(ctx, alice, "Welcome", "Goodbye", "final chain body\n", "rename welcome to goodbye", welcomeRevision))
	finalRevision := wikiTestRevision(t, ctx, wikiPath, "Goodbye")

	err := repo.EditWikiPage(ctx, bob, "Home", "Home", "stale chain body\n", "bob chain race", baseRevision)
	conflict, ok := IsErrWikiRevisionConflict(err)
	require.True(t, ok, "expected revision conflict, got: %v", err)
	assert.False(t, conflict.Deleted)
	assert.Equal(t, "Goodbye", conflict.Name)
	assert.Equal(t, "final chain body\n", conflict.Content)
	assert.Equal(t, finalRevision, conflict.Revision)

	assert.Equal(t, []string{"rename welcome to goodbye", "rename home to welcome", "initial page"}, wikiTestLogSubjects(t, ctx, wikiPath))
	assert.False(t, wikiTestFileExists(t, ctx, wikiPath, "Home"))
	assert.False(t, wikiTestFileExists(t, ctx, wikiPath, "Welcome"))
	assert.True(t, wikiTestFileExists(t, ctx, wikiPath, "Goodbye"))
	assert.Equal(t, "final chain body\n", wikiTestContent(t, ctx, wikiPath, "Goodbye"))
}
