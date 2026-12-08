package database

import (
	"path/filepath"
	"strconv"

	"gogs.io/gogs/internal/cryptox"
)

const (
	EnvAuthUserID          = "GOGS_AUTH_USER_ID"
	EnvAuthUserName        = "GOGS_AUTH_USER_NAME"
	EnvAuthUserEmail       = "GOGS_AUTH_USER_EMAIL"
	EnvRepoOwnerName       = "GOGS_REPO_OWNER_NAME"
	EnvRepoOwnerSaltMd5    = "GOGS_REPO_OWNER_SALT_MD5"
	EnvRepoID              = "GOGS_REPO_ID"
	EnvRepoName            = "GOGS_REPO_NAME"
	EnvRepoCustomHooksPath = "GOGS_REPO_CUSTOM_HOOKS_PATH"
	// EnvDeployKeyID is the ID of the deploy_key row that authenticated the
	// push, set only for a deploy key with a branch scope. The pre-receive
	// hook reloads the row to authorize each ref.
	EnvDeployKeyID = "GOGS_DEPLOY_KEY_ID"
)

type ComposeHookEnvsOptions struct {
	AuthUser *User
	// DeployKeyID is the deploy_key row ID of a branch-scoped deploy key, or 0
	// for a user push or a read-only deploy key.
	DeployKeyID int64
	OwnerName   string
	OwnerSalt   string
	RepoID      int64
	RepoName    string
	RepoPath    string
}

func ComposeHookEnvs(opts ComposeHookEnvsOptions) []string {
	var authUserID int64
	var authUserName, authUserEmail string
	if opts.AuthUser != nil {
		authUserID = opts.AuthUser.ID
		authUserName = opts.AuthUser.Name
		authUserEmail = opts.AuthUser.Email
	}
	envs := []string{
		"SSH_ORIGINAL_COMMAND=1",
		EnvAuthUserID + "=" + strconv.FormatInt(authUserID, 10),
		EnvAuthUserName + "=" + authUserName,
		EnvAuthUserEmail + "=" + authUserEmail,
		EnvRepoOwnerName + "=" + opts.OwnerName,
		EnvRepoOwnerSaltMd5 + "=" + cryptox.MD5(opts.OwnerSalt),
		EnvRepoID + "=" + strconv.FormatInt(opts.RepoID, 10),
		EnvRepoName + "=" + opts.RepoName,
		EnvRepoCustomHooksPath + "=" + filepath.Join(opts.RepoPath, "custom_hooks"),
		EnvDeployKeyID + "=" + strconv.FormatInt(opts.DeployKeyID, 10),
	}
	return envs
}
