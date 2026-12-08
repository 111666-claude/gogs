package integrationtests

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gogs.io/gogs/internal/database"
)

// deployKeyRefOnDisk returns the SHA the given ref points to in the bare
// repository on disk, and whether the ref exists.
func deployKeyRefOnDisk(t *testing.T, repo *Repository, ref string) (string, bool) {
	t.Helper()

	out, err := gitCommand(t.TempDir(), "--git-dir", database.RepoPath(repo.Owner, repo.Name), "rev-parse", "--verify", ref).CombinedOutput()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// protectBranchByWeb toggles branch protection through the web settings API as
// the repository owner.
func protectBranchByWeb(t *testing.T, owner *User, repo *Repository, branch string, body map[string]any) {
	t.Helper()

	c := authenticatedClient(t, owner)
	path := repoSettingsAPIPath(repo, "/settings/branches/"+branch)
	status, resp := c.do(http.MethodPut, path, body)
	require.Equal(t, http.StatusNoContent, status, "protect branch %s: %s", branch, resp)
}

// TestSSHDeployKeyBranchScope verifies that a deploy key can carry an optional
// branch scope: the key pushes only matching branches, every ref of a receive
// is checked, out-of-scope refs, force pushes and deletions are rejected,
// protected branch rules still apply, the same public key keeps separate
// permissions in another repository, and revoking one relation fails new
// pushes immediately.
func TestSSHDeployKeyBranchScope(t *testing.T) {
	t.Parallel()

	owner := seedUser(t, CreateUserOptions{})
	// repoScope is the release-bot repository with a release/* scope.
	repoScope := seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true, Private: true})
	// repoOther uses the same public key with its own, different scope.
	repoOther := seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true, Private: true})

	key, content := sshNewKey(t)
	scopeKey, err := database.Handle.DeployKeys().Add(t.Context(), logger, repoScope.ID, UniqueName("release-bot-"), content, []string{"release/*"})
	require.NoError(t, err)
	otherKey, err := database.Handle.DeployKeys().Add(t.Context(), logger, repoOther.ID, UniqueName("release-bot-"), content, []string{"main"})
	require.NoError(t, err)
	require.Equal(t, scopeKey.KeyID, otherKey.KeyID, "the repositories share the public key")
	key.id = scopeKey.KeyID

	headMain := gitMainOnDisk(t, repoScope)

	// The scoped key can still read the repository.
	cloneDir := key.clone(t, repoScope)
	assert.Equal(t, headMain, gitRun(t, cloneDir, "rev-parse", "HEAD"))

	t.Run("matching release branch push", func(t *testing.T) {
		gitRun(t, cloneDir, "checkout", "-b", "release/x")
		want := gitCommitFile(t, cloneDir, "artifact.txt")
		out, err := key.git(cloneDir, "push", "origin", "release/x")
		require.NoError(t, err, "push release/x: %s", out)
		got, ok := deployKeyRefOnDisk(t, repoScope, "refs/heads/release/x")
		require.True(t, ok)
		assert.Equal(t, want, got)
		assert.Equal(t, headMain, gitMainOnDisk(t, repoScope), "main must not move")
	})

	t.Run("main outside scope is rejected", func(t *testing.T) {
		mainDir := key.clone(t, repoScope)
		gitCommitFile(t, mainDir, "main-file.txt")
		out, err := key.git(mainDir, "push", "origin", "main")
		require.Error(t, err, "main push succeeded: %s", out)
		assert.Contains(t, out, "outside the branch scope")
		assert.Equal(t, headMain, gitMainOnDisk(t, repoScope))
	})

	t.Run("mixed push is atomic", func(t *testing.T) {
		mixDir := key.clone(t, repoScope)
		releaseXBefore, ok := deployKeyRefOnDisk(t, repoScope, "refs/heads/release/x")
		require.True(t, ok)

		// One new in-scope ref and one out-of-scope main update in one receive.
		gitRun(t, mixDir, "checkout", "-b", "release/mixed")
		gitCommitFile(t, mixDir, "mixed-release.txt")
		gitRun(t, mixDir, "checkout", "main")
		gitCommitFile(t, mixDir, "mixed-main.txt")

		out, err := key.git(mixDir, "push", "origin", "release/mixed", "main")
		require.Error(t, err, "mixed push succeeded: %s", out)
		assert.Contains(t, out, "outside the branch scope")

		// The whole receive is rejected: neither ref is applied, and the
		// earlier release/x is untouched.
		if _, ok := deployKeyRefOnDisk(t, repoScope, "refs/heads/release/mixed"); ok {
			t.Fatalf("release/mixed was applied despite the rejected mixed push: %s", out)
		}
		assert.Equal(t, headMain, gitMainOnDisk(t, repoScope), "main was applied despite the rejection")
		releaseXAfter, ok := deployKeyRefOnDisk(t, repoScope, "refs/heads/release/x")
		require.True(t, ok)
		assert.Equal(t, releaseXBefore, releaseXAfter)
	})

	t.Run("force push and deletion are denied by default", func(t *testing.T) {
		// Rewrite the tip of release/x locally and try to force it.
		gitRun(t, cloneDir, "commit", "--amend", "-m", "Rewritten artifact")
		amended := gitRun(t, cloneDir, "rev-parse", "HEAD")
		out, err := key.git(cloneDir, "push", "--force", "origin", "release/x")
		require.Error(t, err, "force push succeeded: %s", out)
		assert.Contains(t, out, "cannot be force pushed with a scoped deploy key")
		got, ok := deployKeyRefOnDisk(t, repoScope, "refs/heads/release/x")
		require.True(t, ok)
		assert.NotEqual(t, amended, got, "force push moved release/x")

		// Deleting the scoped branch is denied too.
		out, err = key.git(cloneDir, "push", "origin", ":release/x")
		require.Error(t, err, "delete push succeeded: %s", out)
		assert.Contains(t, out, "cannot be deleted with a scoped deploy key")
		got, ok = deployKeyRefOnDisk(t, repoScope, "refs/heads/release/x")
		require.True(t, ok)
		assert.Equal(t, "release/x", gitRun(t, cloneDir, "branch", "--show-current"))
		assert.NotEmpty(t, got)
	})

	t.Run("protected branch rules still apply", func(t *testing.T) {
		releaseXHead, ok := deployKeyRefOnDisk(t, repoScope, "refs/heads/release/x")
		require.True(t, ok)

		protectBranchByWeb(t, owner, repoScope, "release/x", map[string]any{"protected": true})

		// The existing protection rejects the force push with its own message,
		// even though the branch is inside the key scope.
		out, err := key.git(cloneDir, "push", "--force", "origin", "release/x")
		require.Error(t, err, "protected force push succeeded: %s", out)
		assert.Contains(t, out, "Branch 'release/x' is protected from force push")
		got, ok := deployKeyRefOnDisk(t, repoScope, "refs/heads/release/x")
		require.True(t, ok)
		assert.Equal(t, releaseXHead, got)

		// And its deletion rule still applies.
		out, err = key.git(cloneDir, "push", "origin", ":release/x")
		require.Error(t, err, "protected delete succeeded: %s", out)
		assert.Contains(t, out, "Branch 'release/x' is protected from deletion")
		got, ok = deployKeyRefOnDisk(t, repoScope, "refs/heads/release/x")
		require.True(t, ok)
		assert.Equal(t, releaseXHead, got)

		// A fast-forward push to the protected in-scope branch still works.
		ffDir := key.clone(t, repoScope)
		gitRun(t, ffDir, "checkout", "release/x")
		ffSHA := gitCommitFile(t, ffDir, "next-artifact.txt")
		out, err = key.git(ffDir, "push", "origin", "release/x")
		require.NoError(t, err, "fast-forward to protected release/x: %s", out)
		got, ok = deployKeyRefOnDisk(t, repoScope, "refs/heads/release/x")
		require.True(t, ok)
		assert.Equal(t, ffSHA, got)

		// Requiring a pull request blocks the deploy key even on a matching,
		// fast-forward update.
		protectBranchByWeb(t, owner, repoScope, "release/x", map[string]any{
			"protected":          true,
			"requirePullRequest": true,
		})
		prDir := key.clone(t, repoScope)
		gitRun(t, prDir, "checkout", "release/x")
		gitCommitFile(t, prDir, "pr-blocked.txt")
		out, err = key.git(prDir, "push", "origin", "release/x")
		require.Error(t, err, "pull-request-protected push succeeded: %s", out)
		assert.Contains(t, out, "must be merged through pull request")
		got, ok = deployKeyRefOnDisk(t, repoScope, "refs/heads/release/x")
		require.True(t, ok)
		assert.Equal(t, ffSHA, got)
	})

	t.Run("same public key has separate scope in another repository", func(t *testing.T) {
		otherDir := key.clone(t, repoOther)
		otherMainHead := gitMainOnDisk(t, repoOther)

		// The other repository scopes the key to main, so a main push works.
		otherMain := gitCommitFile(t, otherDir, "other-main.txt")
		out, err := key.git(otherDir, "push", "origin", "main")
		require.NoError(t, err, "push main to other repo: %s", out)
		assert.Equal(t, otherMain, gitMainOnDisk(t, repoOther))

		// Its release/* ref is out of scope there.
		gitRun(t, otherDir, "checkout", "-b", "release/x")
		gitCommitFile(t, otherDir, "other-release.txt")
		out, err = key.git(otherDir, "push", "origin", "release/x")
		require.Error(t, err, "release push to other repo succeeded: %s", out)
		assert.Contains(t, out, "outside the branch scope")
		if _, ok := deployKeyRefOnDisk(t, repoOther, "refs/heads/release/x"); ok {
			t.Fatal("release/x was applied to the other repository")
		}
		assert.Equal(t, otherMain, gitMainOnDisk(t, repoOther))
		assert.NotEqual(t, otherMainHead, gitMainOnDisk(t, repoOther))
	})

	t.Run("revoking one repository relation invalidates new pushes immediately", func(t *testing.T) {
		// Prepare a checkout while the key is still valid.
		revokedDir := key.clone(t, repoScope)
		gitRun(t, revokedDir, "checkout", "release/x")
		beforeRevokePush, ok := deployKeyRefOnDisk(t, repoScope, "refs/heads/release/x")
		require.True(t, ok)
		gitCommitFile(t, revokedDir, "after-revoke.txt")

		c := authenticatedClient(t, owner)
		status, body := c.do(http.MethodDelete,
			repoSettingsAPIPath(repoScope, "/settings/keys/"+strconv.FormatInt(scopeKey.ID, 10)),
			repoSettingsNoBody)
		require.Equal(t, http.StatusNoContent, status, "delete deploy key: %s", body)

		// The relation row is gone while the shared public key and the other
		// repository relation remain.
		_, err := database.Handle.DeployKeys().GetByID(t.Context(), scopeKey.ID)
		assert.True(t, database.IsErrDeployKeyNotExist(err))
		_, err = database.Handle.PublicKeys().GetByID(t.Context(), scopeKey.KeyID)
		require.NoError(t, err, "the shared public key must stay for the other repository")
		_, err = database.Handle.DeployKeys().GetByID(t.Context(), otherKey.ID)
		require.NoError(t, err)

		// A new push to the revoked repository is rejected at authorization,
		// even though the same private key still authenticates and the public
		// key row exists for the other repository.
		out, err := key.git(revokedDir, "push", "origin", "release/x")
		require.Error(t, err, "push after revocation succeeded: %s", out)
		assert.Contains(t, out, "Key access denied")
		got, ok := deployKeyRefOnDisk(t, repoScope, "refs/heads/release/x")
		require.True(t, ok)
		assert.Equal(t, beforeRevokePush, got)

		// The other repository still accepts pushes with the same key.
		otherDir := key.clone(t, repoOther)
		gitCommitFile(t, otherDir, "still-works.txt")
		out, err = key.git(otherDir, "push", "origin", "main")
		require.NoError(t, err, "push to the other repository after revocation: %s", out)
	})
}

// TestSSHDeployKeyBranchScopeServTransport runs the mixed-push atomicity check
// through "gogs serv" with the key ID, exactly like the command Gogs writes to
// the authorized_keys file for system OpenSSH.
func TestSSHDeployKeyBranchScopeServTransport(t *testing.T) {
	t.Parallel()

	owner := seedUser(t, CreateUserOptions{})
	repo := seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true, Private: true})
	_, content := sshNewKey(t)
	deployKey, err := database.Handle.DeployKeys().Add(t.Context(), logger, repo.ID, UniqueName("serv-bot-"), content, []string{"release/*"})
	require.NoError(t, err)

	serv := servProgram(t, deployKey.KeyID)
	servGit := func(dir string, args ...string) (string, error) {
		cmd := gitCommand(dir, args...)
		cmd.Env = append(cmd.Env, "GIT_SSH="+serv)
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	dir := filepath.Join(t.TempDir(), "clone")
	out, err := servGit(filepath.Dir(dir), "clone",
		"ssh://git@localhost/"+owner.Name+"/"+repo.Name+".git", dir)
	require.NoError(t, err, "serv clone: %s", out)

	head := gitMainOnDisk(t, repo)
	gitRun(t, dir, "checkout", "-b", "release/serv")
	gitCommitFile(t, dir, "serv-release.txt")
	gitRun(t, dir, "checkout", "main")
	gitCommitFile(t, dir, "serv-main.txt")

	out, err = servGit(dir, "push", "origin", "release/serv", "main")
	require.Error(t, err, "serv mixed push succeeded: %s", out)
	assert.Contains(t, out, "outside the branch scope")

	if _, ok := deployKeyRefOnDisk(t, repo, "refs/heads/release/serv"); ok {
		t.Fatal("release/serv was applied despite the rejected mixed push")
	}
	assert.Equal(t, head, gitMainOnDisk(t, repo))
}

// TestDeployKeyBranchScopeHTTPAPI covers the configuration surfaces: the API
// v1 deploy key endpoints with a branch_patterns array and the web settings
// endpoint with a newline-separated branchPatterns textarea, including updates
// and validation errors.
func TestDeployKeyBranchScopeHTTPAPI(t *testing.T) {
	t.Parallel()

	owner := seedUser(t, CreateUserOptions{})
	repo := seedRepository(t, owner.ID, CreateRepositoryOptions{AutoInit: true})
	_, keyContent := sshNewKey(t)

	api := apiV1Client(t, owner)
	apiPath := apiV1RepoPath(repo, "/keys")

	status, body := api.do(http.MethodPost, apiPath, map[string]any{
		"title":           UniqueName("api-scope-"),
		"key":             keyContent,
		"branch_patterns": []string{"release/*"},
	})
	require.Equal(t, http.StatusCreated, status, "create deploy key: %s", body)

	var created struct {
		ID             int64    `json:"id"`
		ReadOnly       bool     `json:"read_only"`
		BranchPatterns []string `json:"branch_patterns"`
	}
	require.NoError(t, json.Unmarshal(body, &created))
	require.NotZero(t, created.ID)
	assert.False(t, created.ReadOnly)
	assert.Equal(t, []string{"release/*"}, created.BranchPatterns)

	var apiList []struct {
		ID             int64    `json:"id"`
		ReadOnly       bool     `json:"read_only"`
		BranchPatterns []string `json:"branch_patterns"`
	}
	api.doJSON(http.MethodGet, apiPath, nil, http.StatusOK, &apiList)
	require.Len(t, apiList, 1)
	assert.Equal(t, created.ID, apiList[0].ID)
	assert.Equal(t, []string{"release/*"}, apiList[0].BranchPatterns)

	patchPath := apiV1RepoPath(repo, "/keys/"+strconv.FormatInt(created.ID, 10))
	status, body = api.do(http.MethodPatch, patchPath, map[string]any{
		"branch_patterns": []string{"main", "release/*"},
	})
	require.Equal(t, http.StatusOK, status, "patch scope: %s", body)
	var patched struct {
		ReadOnly       bool     `json:"read_only"`
		BranchPatterns []string `json:"branch_patterns"`
	}
	require.NoError(t, json.Unmarshal(body, &patched))
	assert.False(t, patched.ReadOnly)
	assert.Equal(t, []string{"main", "release/*"}, patched.BranchPatterns)

	status, body = api.do(http.MethodPatch, patchPath, map[string]any{
		"branch_patterns": []string{"bad..pattern"},
	})
	assert.Equal(t, http.StatusUnprocessableEntity, status, "invalid pattern: %s", body)

	status, body = api.do(http.MethodPatch, patchPath, map[string]any{
		"branch_patterns": []string{},
	})
	require.Equal(t, http.StatusOK, status, "clear scope: %s", body)
	var cleared struct {
		ReadOnly       bool     `json:"read_only"`
		BranchPatterns []string `json:"branch_patterns"`
	}
	require.NoError(t, json.Unmarshal(body, &cleared))
	assert.True(t, cleared.ReadOnly)
	assert.Empty(t, cleared.BranchPatterns)

	// The web settings API takes the textarea value as one string.
	web := authenticatedClient(t, owner)
	webPath := repoSettingsAPIPath(repo, "/settings/keys")
	_, webContent := sshNewKey(t)
	status, body = web.do(http.MethodPost, webPath, map[string]any{
		"title":          UniqueName("web-scope-"),
		"content":        webContent,
		"branchPatterns": "release/x\nrelease/*\n",
	})
	require.Equal(t, http.StatusCreated, status, "web create deploy key: %s", body)

	var webList struct {
		Items []struct {
			ID             int64    `json:"id"`
			Name           string   `json:"name"`
			BranchPatterns []string `json:"branchPatterns"`
		} `json:"items"`
	}
	web.doJSON(http.MethodGet, webPath, nil, http.StatusOK, &webList)
	require.Len(t, webList.Items, 2)

	var webKey struct {
		ID             int64    `json:"id"`
		Name           string   `json:"name"`
		BranchPatterns []string `json:"branchPatterns"`
	}
	for _, item := range webList.Items {
		if len(item.BranchPatterns) > 0 {
			webKey = item
		}
	}
	require.NotZero(t, webKey.ID, "web key with scope not found: %+v", webList.Items)
	assert.Equal(t, []string{"release/x", "release/*"}, webKey.BranchPatterns)

	status, body = web.do(http.MethodPatch, webPath+"/"+strconv.FormatInt(webKey.ID, 10), map[string]any{
		"branchPatterns": "main",
	})
	require.Equal(t, http.StatusNoContent, status, "web patch scope: %s", body)

	status, body = web.do(http.MethodPatch, webPath+"/"+strconv.FormatInt(webKey.ID, 10), map[string]any{
		"branchPatterns": "nope~bad",
	})
	assert.Equal(t, http.StatusBadRequest, status, "web invalid pattern: %s", body)
	assert.Contains(t, string(body), "branchPatterns")
}
