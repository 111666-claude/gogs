package database

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/cockroachdb/errors"

	"gogs.io/gogs/internal/git"
	"gogs.io/gogs/internal/osx"
	"gogs.io/gogs/internal/pathx"
	"gogs.io/gogs/internal/repox"
	"gogs.io/gogs/internal/sync"
)

var wikiWorkingPool = sync.NewExclusivePool()

// WikiBranch returns the branch name used by the wiki repository. It checks if
// "main" branch exists, otherwise falls back to "master".
func WikiBranch(ctx context.Context, repoPath string) string {
	if git.RepoHasBranch(ctx, repoPath, "main") {
		return "main"
	}
	return "master"
}

// CleanWikiPageName returns the name of the file of a wiki page without its
// extension. It enforces single-level hierarchy by replacing all "/" with
// spaces.
func CleanWikiPageName(name string) string {
	return strings.ReplaceAll(pathx.Clean(name), "/", " ")
}

// WikiCloneLink returns clone URLs of repository wiki.
//
// Deprecated: Use repox.NewCloneLink instead.
func (r *Repository) WikiCloneLink() (cl *repox.CloneLink) {
	return r.cloneLink(true)
}

// WikiPath returns wiki data path by given user and repository name.
func WikiPath(userName, repoName string) string {
	// 🚨 SECURITY: Prevent path traversal in repository name.
	return filepath.Join(repox.UserPath(userName), pathx.Clean(strings.ToLower(repoName))+".wiki.git")
}

func (r *Repository) WikiPath() string {
	return WikiPath(r.MustOwner().Name, r.Name)
}

// HasWiki returns true if repository has wiki.
func (r *Repository) HasWiki() bool {
	return osx.IsDir(r.WikiPath())
}

// HasWikiPages returns true if the wiki has a branch of pages. A wiki that a
// push created before pushing anything, e.g., a dry run, has none.
func (r *Repository) HasWikiPages(ctx context.Context) bool {
	wikiPath := r.WikiPath()
	return git.RepoHasBranch(ctx, wikiPath, WikiBranch(ctx, wikiPath))
}

// InitWiki initializes a wiki for repository,
// it does nothing when repository already has wiki.
func (r *Repository) InitWiki(ctx context.Context) error {
	// Stopping midway, e.g., when the client disconnects, would leave a
	// partial change behind.
	ctx = context.WithoutCancel(ctx)

	if r.HasWiki() {
		return nil
	}

	if err := git.Init(ctx, r.WikiPath(), git.InitOptions{Bare: true}); err != nil {
		return errors.Newf("init repository: %v", err)
	}
	return nil
}

// InitWikiForPush creates the wiki repository for a push to a wiki that has no
// pages yet, so a wiki can be started by pushing to it instead of from the web.
// It does nothing when the repository has no wiki or uses an external one.
func (r *Repository) InitWikiForPush(ctx context.Context) error {
	if !r.EnableWiki || r.EnableExternalWiki {
		return nil
	}
	return r.InitWiki(ctx)
}

// UpdateWikiHEAD points HEAD of the wiki in the path to the branch of its pages
// when the branch HEAD names does not exist, e.g., after the first push to the
// wiki used another branch name, so that clones check out the pages.
func UpdateWikiHEAD(ctx context.Context, wikiPath string) error {
	_, err := resolveMissingDefaultBranch(ctx, wikiPath, "", WikiBranch(ctx, wikiPath))
	return err
}

// wikiParent returns the branch that wiki pages are committed to and its
// latest commit, which is nil when the wiki has no pages yet.
func (r *Repository) wikiParent(ctx context.Context) (string, *git.Commit, error) {
	wikiPath := r.WikiPath()
	wikiRepo, err := git.Open(wikiPath)
	if err != nil {
		return "", nil, errors.Wrap(err, "open wiki repository")
	}

	branch := WikiBranch(ctx, wikiPath)
	if wikiRepo.HasBranch(ctx, branch) {
		parent, err := wikiRepo.BranchCommit(ctx, branch)
		if err != nil {
			return "", nil, errors.Wrapf(err, "get commit of branch %q", branch)
		}
		return branch, parent, nil
	}

	// The first page goes to the branch that HEAD names, so that cloning the wiki
	// checks it out.
	ref, err := wikiRepo.SymbolicRef(ctx)
	if err == nil && strings.HasPrefix(ref, git.RefsHeads) {
		branch = strings.TrimPrefix(ref, git.RefsHeads)
	}
	return branch, nil, nil
}

// wikiPageRevision returns the full ID of the latest commit that changed the
// page file at filename in the history of at. It returns an empty string when
// no commit touches the file.
func wikiPageRevision(ctx context.Context, wikiRepo *git.Repository, at *git.Commit, filename string) (string, error) {
	commits, err := wikiRepo.Log(ctx, at.ID.String(), git.LogOptions{MaxCount: 1, Path: filename})
	if err != nil {
		return "", errors.Wrapf(err, "get last commit of wiki page %q", filename)
	}
	if len(commits) == 0 {
		return "", nil
	}
	return commits[0].ID.String(), nil
}

// wikiPageContent returns the body of the page file at filename in the commit.
func wikiPageContent(ctx context.Context, commit *git.Commit, filename string) (string, error) {
	blob, err := commit.Blob(ctx, filename)
	if err != nil {
		return "", errors.Wrapf(err, "get wiki page blob %q", filename)
	}
	p, err := blob.Bytes(ctx)
	if err != nil {
		return "", errors.Wrapf(err, "read wiki page blob %q", filename)
	}
	return string(p), nil
}

// wikiNextRenamePath returns the page that replaced path in the newest commit
// touching it, when path is absent at the current commit. A wiki save that
// renames a page removes the old file and adds the new one in the same commit;
// Git may not pair them as a rename when the body changed heavily, so the
// single added .md file is used as the successor. It returns an empty path
// when the file was deleted without a successor.
func wikiNextRenamePath(ctx context.Context, wikiRepo *git.Repository, at *git.Commit, path, targetFilename string) (string, error) {
	removals, err := wikiRepo.Log(ctx, at.ID.String(), git.LogOptions{MaxCount: 1, Path: path})
	if err != nil {
		return "", errors.Wrapf(err, "find removal commit of wiki page %q", path)
	}
	if len(removals) == 0 {
		return "", nil
	}
	statuses, err := wikiRepo.CommitNameStatus(ctx, removals[0].ID.String())
	if err != nil {
		return "", errors.Wrapf(err, "list changes of commit %s", removals[0].ID)
	}
	var renamedTo string
	var addedPages []string
	for _, st := range statuses {
		if (st.Status == "R" || st.Status == "C") && st.OldPath == path {
			renamedTo = st.Path
		}
		if (st.Status == "A" || st.Status == "R" || st.Status == "C") &&
			strings.HasSuffix(st.Path, ".md") && st.Path != path {
			addedPages = append(addedPages, st.Path)
		}
	}
	if renamedTo == "" {
		switch {
		case len(addedPages) == 1:
			renamedTo = addedPages[0]
		case len(addedPages) > 1 && slices.Contains(addedPages, targetFilename):
			// A stale client that also renamed the page names the destination.
			renamedTo = targetFilename
		}
	}
	return renamedTo, nil
}

// wikiRevisionConflict checks whether expectedRevision is still the revision
// of the page the write is based on. It returns nil when the revision matches
// and the write may proceed. A non-nil conflict carries the current page
// state, including the page that replaced a renamed one (following a chain of
// renames), so the client can merge instead of overwriting. The caller holds
// the per-repository wiki lock, and the check runs before any commit is built.
func (r *Repository) wikiRevisionConflict(ctx context.Context, wikiRepo *git.Repository, parent *git.Commit, oldTitle, expectedRevision, targetFilename string) (*ErrWikiRevisionConflict, error) {
	if parent == nil {
		return nil, errors.New("wiki has no pages")
	}
	oldName := CleanWikiPageName(oldTitle)
	oldFilename := oldName + ".md"

	entry, err := treeEntry(ctx, parent, oldFilename)
	if err != nil {
		return nil, err
	}
	if entry != nil && !entry.IsTree() {
		currentRevision, err := wikiPageRevision(ctx, wikiRepo, parent, oldFilename)
		if err != nil {
			return nil, err
		}
		if currentRevision == expectedRevision {
			return nil, nil
		}
		content, err := wikiPageContent(ctx, parent, oldFilename)
		if err != nil {
			return nil, err
		}
		return &ErrWikiRevisionConflict{
			Revision: currentRevision,
			Name:     oldName,
			Content:  content,
		}, nil
	}

	// The old file is gone at the current head, so the page was deleted or
	// renamed, possibly through several renames. Follow the chain to the page
	// that exists now so the conflict carries mergeable content.
	deletedConflict := &ErrWikiRevisionConflict{Revision: parent.ID.String(), Name: oldName, Deleted: true}
	currentPath := oldFilename
	visited := map[string]bool{currentPath: true}
	for {
		nextPath, err := wikiNextRenamePath(ctx, wikiRepo, parent, currentPath, targetFilename)
		if err != nil {
			return nil, err
		}
		if nextPath == "" {
			return deletedConflict, nil
		}
		successor, err := treeEntry(ctx, parent, nextPath)
		if err != nil {
			return nil, err
		}
		if successor != nil && !successor.IsTree() {
			currentRevision, err := wikiPageRevision(ctx, wikiRepo, parent, nextPath)
			if err != nil {
				return nil, err
			}
			content, err := wikiPageContent(ctx, parent, nextPath)
			if err != nil {
				return nil, err
			}
			return &ErrWikiRevisionConflict{
				Revision: currentRevision,
				Name:     strings.TrimSuffix(nextPath, ".md"),
				Content:  content,
			}, nil
		}
		// The successor was itself renamed or deleted later; follow the next
		// hop. The visited set bounds the chain against cycles.
		if visited[nextPath] {
			return deletedConflict, nil
		}
		visited[nextPath] = true
		currentPath = nextPath
	}
}

// updateWikiPage adds new page to repository wiki, or changes the page named
// oldTitle when isNew is false. Titles are page names, not URLs.
// expectedRevision is the page revision the edit was read at; when it is
// non-empty and no longer current, the write is refused with
// ErrWikiRevisionConflict and no commit is created. An empty revision keeps the
// legacy last-write-wins behavior for clients that do not send revisions.
func (r *Repository) updateWikiPage(ctx context.Context, doer *User, oldTitle, title, content, message, expectedRevision string, isNew bool) error {
	wikiWorkingPool.CheckIn(strconv.FormatInt(r.ID, 10))
	defer wikiWorkingPool.CheckOut(strconv.FormatInt(r.ID, 10))

	if err := r.InitWiki(ctx); err != nil {
		return errors.Newf("InitWiki: %v", err)
	}

	branch, parent, err := r.wikiParent(ctx)
	if err != nil {
		return err
	}

	title = CleanWikiPageName(title)
	filename := title + ".md"
	if message == "" {
		message = "Update page '" + title + "'"
	}
	sig := &git.Signature{Name: doer.DisplayName(), Email: doer.Email}

	if !isNew && expectedRevision != "" {
		wikiRepo, err := git.Open(r.WikiPath())
		if err != nil {
			return errors.Wrap(err, "open wiki repository")
		}
		conflict, err := r.wikiRevisionConflict(ctx, wikiRepo, parent, oldTitle, expectedRevision, filename)
		if err != nil {
			return err
		}
		if conflict != nil {
			return *conflict
		}
	}

	_, err = commitAndPush(ctx, r.WikiPath(), parent, branch, message, sig, sig, git.PushOptions{}, func(tmpRepo *git.Repository) error {
		if parent != nil {
			if isNew {
				entry, err := treeEntry(ctx, parent, filename)
				if err != nil {
					return err
				} else if entry != nil {
					return ErrWikiAlreadyExist{filename}
				}
			} else {
				oldFilename := CleanWikiPageName(oldTitle) + ".md"
				if oldFilename != filename {
					entry, err := treeEntry(ctx, parent, filename)
					if err != nil {
						return err
					} else if entry != nil {
						return ErrWikiAlreadyExist{filename}
					}
				}
				entry, err := treeEntry(ctx, parent, oldFilename)
				if err != nil {
					return err
				} else if entry != nil && !entry.IsTree() {
					if err = tmpRepo.RemoveFromIndex(ctx, oldFilename); err != nil {
						return errors.Wrapf(err, "remove %q", oldFilename)
					}
				}
			}
		}

		err := tmpRepo.AddToIndex(ctx, git.IndexFile{Path: filename, Content: strings.NewReader(content)})
		return errors.Wrapf(err, "add %q", filename)
	})
	return err
}

func (r *Repository) AddWikiPage(ctx context.Context, doer *User, title, content, message string) error {
	return r.updateWikiPage(ctx, doer, "", title, content, message, "", true)
}

// EditWikiPage changes the page named oldTitle and possibly renames it to
// title. expectedRevision is the revision the client read the page at; an
// empty value opts into the legacy last-write-wins behavior.
func (r *Repository) EditWikiPage(ctx context.Context, doer *User, oldTitle, title, content, message, expectedRevision string) error {
	return r.updateWikiPage(ctx, doer, oldTitle, title, content, message, expectedRevision, false)
}

// DeleteWikiPage removes the page named title. expectedRevision is the
// revision the client read the page at; an empty value skips the revision
// precondition and keeps the legacy behavior.
func (r *Repository) DeleteWikiPage(ctx context.Context, doer *User, title, expectedRevision string) (err error) {
	wikiWorkingPool.CheckIn(strconv.FormatInt(r.ID, 10))
	defer wikiWorkingPool.CheckOut(strconv.FormatInt(r.ID, 10))

	branch, parent, err := r.wikiParent(ctx)
	if err != nil {
		return err
	} else if parent == nil {
		return errors.New("wiki has no pages")
	}

	title = CleanWikiPageName(title)
	filename := title + ".md"

	if expectedRevision != "" {
		wikiRepo, err := git.Open(r.WikiPath())
		if err != nil {
			return errors.Wrap(err, "open wiki repository")
		}
		conflict, err := r.wikiRevisionConflict(ctx, wikiRepo, parent, title, expectedRevision, filename)
		if err != nil {
			return err
		}
		if conflict != nil {
			return *conflict
		}
	}

	sig := &git.Signature{Name: doer.DisplayName(), Email: doer.Email}
	_, err = commitAndPush(ctx, r.WikiPath(), parent, branch, "Delete page '"+title+"'", sig, sig, git.PushOptions{}, func(tmpRepo *git.Repository) error {
		entry, err := treeEntry(ctx, parent, filename)
		if err != nil {
			return err
		} else if entry == nil || entry.IsTree() {
			return nil
		}
		if err = tmpRepo.RemoveFromIndex(ctx, filename); err != nil {
			return errors.Wrapf(err, "remove %q", filename)
		}
		return nil
	})
	return err
}
