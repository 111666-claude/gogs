package web

import (
	"net/http"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/flamego/flamego"
	"unknwon.dev/x/logx"

	"gogs.io/gogs/internal/conf"
	"gogs.io/gogs/internal/database"
	"gogs.io/gogs/internal/git"
	"gogs.io/gogs/internal/i18n"
	"gogs.io/gogs/internal/markup"
	"gogs.io/gogs/internal/repox"
)

// withRepoWiki lets through the viewers who can read the wiki of the
// repository. Unauthenticated visitors and others without access can read it when
// the repository allows public wikis. A repository that uses an external wiki
// has none here.
func withRepoWiki(c flamego.Context, repoCtx *repoContext) {
	repo := repoCtx.Repo
	if !repo.EnableWiki || repo.EnableExternalWiki || (!repoCtx.Viewer.CanRead() && !repo.CanGuestViewWiki()) {
		writeErrorResponse(c.ResponseWriter(), http.StatusNotFound, errors.New("wiki does not exist"))
	}
}

// viewerCanWriteWiki reports whether the viewer can change the wiki. The wiki
// of a mirror follows its source, so it is not changed here.
func viewerCanWriteWiki(repoCtx *repoContext) bool {
	return repoCtx.Viewer.CanWrite() && !repoCtx.Repo.IsMirror
}

// withWikiWriter lets through the viewers who can change the wiki. The wiki is
// not found for others.
func withWikiWriter(c flamego.Context, repoCtx *repoContext) {
	if !viewerCanWriteWiki(repoCtx) {
		writeErrorResponse(c.ResponseWriter(), http.StatusNotFound, errors.New("wiki does not exist"))
	}
}

// wikiPageName returns the name of the page in the query, defaulting to the
// home page.
func wikiPageName(c flamego.Context) string {
	name := database.CleanWikiPageName(c.Query("page"))
	if name == "" {
		return "Home"
	}
	return name
}

// openWiki returns the wiki repository and the latest commit of its branch.
func openWiki(c flamego.Context, repo *database.Repository) (*git.Repository, string, *git.Commit, error) {
	wikiPath := repo.WikiPath()
	wikiRepo, err := git.Open(wikiPath)
	if err != nil {
		return nil, "", nil, errors.Wrap(err, "open wiki repository")
	}
	branch := database.WikiBranch(c.Request().Context(), wikiPath)
	commit, err := wikiRepo.BranchCommit(c.Request().Context(), branch)
	if err != nil {
		return nil, "", nil, errors.Wrap(err, "get branch commit")
	}
	return wikiRepo, branch, commit, nil
}

// wikiPageNames returns the names of the pages at the commit, in the order of
// its tree.
func wikiPageNames(c flamego.Context, commit *git.Commit) ([]string, error) {
	entries, err := commit.Entries(c.Request().Context())
	if err != nil {
		return nil, errors.Wrap(err, "list entries")
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Type() == git.ObjectBlob && strings.HasSuffix(e.Name(), ".md") {
			names = append(names, strings.TrimSuffix(e.Name(), ".md"))
		}
	}
	return names, nil
}

// readWikiPage returns the content of the page, and false when there is no
// such page.
func readWikiPage(c flamego.Context, commit *git.Commit, name string) ([]byte, bool, error) {
	blob, err := commit.Blob(c.Request().Context(), name+".md")
	if err != nil {
		if git.IsErrRevisionNotExist(err) {
			return nil, false, nil
		}
		return nil, false, errors.Wrap(err, "get blob")
	}
	p, err := blob.Bytes(c.Request().Context())
	if err != nil {
		return nil, false, errors.Wrap(err, "read blob")
	}
	return p, true, nil
}

type wikiCloneLinks struct {
	HTTPS string `json:"https,omitempty"`
	SSH   string `json:"ssh,omitempty"`
}

type wikiPageAuthor struct {
	Name string    `json:"name"`
	When time.Time `json:"when"`
}

type wikiPage struct {
	Name string `json:"name"`
	HTML string `json:"html"`
	// Revision is the full ID of the latest commit that changed the page file.
	// It is the precondition a later save echoes back.
	Revision string         `json:"revision"`
	Author   wikiPageAuthor `json:"author"`
}

type repoWikiResponse struct {
	// HasWiki is false until the wiki has a page, and the other fields
	// are then left out.
	HasWiki        bool            `json:"hasWiki"`
	Page           *wikiPage       `json:"page,omitempty"`
	Pages          []string        `json:"pages,omitempty"`
	CloneLinks     *wikiCloneLinks `json:"cloneLinks,omitempty"`
	ViewerCanWrite bool            `json:"viewerCanWrite"`
}

func getRepoWiki(c flamego.Context, logger *logx.Logger, repoCtx *repoContext) (statusCode int, resp *repoWikiResponse, err error) {
	repo := repoCtx.Repo
	resp = &repoWikiResponse{ViewerCanWrite: viewerCanWriteWiki(repoCtx)}
	if !repo.HasWikiPages(c.Request().Context()) {
		return http.StatusOK, resp, nil
	}

	wikiRepo, branch, commit, err := openWiki(c, repo)
	if err != nil {
		logger.Error("Failed to open wiki", "repoID", repo.ID, "error", err)
		return http.StatusInternalServerError, nil, err
	}
	name := wikiPageName(c)
	content, found, err := readWikiPage(c, commit, name)
	// Links written like GitHub's, e.g., "Getting-started", reach the page
	// saved as "Getting started".
	if err == nil && !found && strings.Contains(name, "-") {
		name = strings.ReplaceAll(name, "-", " ")
		content, found, err = readWikiPage(c, commit, name)
	}
	if err != nil {
		logger.Error("Failed to read wiki page", "repoID", repo.ID, "pageName", name, "error", err)
		return http.StatusInternalServerError, nil, err
	} else if !found {
		return http.StatusNotFound, nil, errors.New("page does not exist")
	}
	commits, err := wikiRepo.Log(c.Request().Context(), git.RefsHeads+branch, git.LogOptions{MaxCount: 1, Path: name + ".md"})
	if err != nil || len(commits) == 0 {
		logger.Error("Failed to get last commit of wiki page", "repoID", repo.ID, "pageName", name, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "get last commit")
	}
	pages, err := wikiPageNames(c, commit)
	if err != nil {
		logger.Error("Failed to list wiki pages", "repoID", repo.ID, "error", err)
		return http.StatusInternalServerError, nil, err
	}

	links := repox.NewCloneLink(repoCtx.Owner.Name, repo.Name, true)
	resp.HasWiki = true
	resp.Page = &wikiPage{
		Name:     name,
		HTML:     markAppLinks(markup.MarkdownFile(content, repo.Link()+"/wiki", repoCtx.metas()), repo),
		Revision: commits[0].ID.String(),
		Author:   wikiPageAuthor{Name: commits[0].Author.Name, When: commits[0].Author.When},
	}
	resp.Pages = pages
	resp.CloneLinks = &wikiCloneLinks{}
	if !conf.Repository.DisableHTTPGit {
		resp.CloneLinks.HTTPS = links.HTTPS
	}
	if !conf.SSH.Disabled {
		resp.CloneLinks.SSH = links.SSH
	}
	return http.StatusOK, resp, nil
}

type repoWikiPageItem struct {
	Name      string    `json:"name"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type repoWikiPagesResponse struct {
	Pages          []repoWikiPageItem `json:"pages"`
	ViewerCanWrite bool               `json:"viewerCanWrite"`
}

func getRepoWikiPages(c flamego.Context, logger *logx.Logger, repoCtx *repoContext) (statusCode int, resp *repoWikiPagesResponse, err error) {
	repo := repoCtx.Repo
	resp = &repoWikiPagesResponse{Pages: []repoWikiPageItem{}, ViewerCanWrite: viewerCanWriteWiki(repoCtx)}
	if !repo.HasWikiPages(c.Request().Context()) {
		return http.StatusOK, resp, nil
	}

	wikiRepo, branch, commit, err := openWiki(c, repo)
	if err != nil {
		logger.Error("Failed to open wiki", "repoID", repo.ID, "error", err)
		return http.StatusInternalServerError, nil, err
	}
	names, err := wikiPageNames(c, commit)
	if err != nil {
		logger.Error("Failed to list wiki pages", "repoID", repo.ID, "error", err)
		return http.StatusInternalServerError, nil, err
	}
	for _, name := range names {
		commits, err := wikiRepo.Log(c.Request().Context(), git.RefsHeads+branch, git.LogOptions{MaxCount: 1, Path: name + ".md"})
		if err != nil || len(commits) == 0 {
			logger.Error("Failed to get last commit of wiki page", "repoID", repo.ID, "pageName", name, "error", err)
			return http.StatusInternalServerError, nil, errors.Wrap(err, "get last commit")
		}
		resp.Pages = append(resp.Pages, repoWikiPageItem{Name: name, UpdatedAt: commits[0].Author.When})
	}
	return http.StatusOK, resp, nil
}

type repoWikiPageSource struct {
	Name     string `json:"name"`
	Content  string `json:"content"`
	Revision string `json:"revision"`
}

func getRepoWikiPageSource(c flamego.Context, logger *logx.Logger, repoCtx *repoContext) (statusCode int, resp *repoWikiPageSource, err error) {
	repo := repoCtx.Repo
	if !repo.HasWikiPages(c.Request().Context()) {
		return http.StatusNotFound, nil, errors.New("page does not exist")
	}
	wikiRepo, branch, commit, err := openWiki(c, repo)
	if err != nil {
		logger.Error("Failed to open wiki", "repoID", repo.ID, "error", err)
		return http.StatusInternalServerError, nil, err
	}
	name := wikiPageName(c)
	content, found, err := readWikiPage(c, commit, name)
	if err != nil {
		logger.Error("Failed to read wiki page", "repoID", repo.ID, "pageName", name, "error", err)
		return http.StatusInternalServerError, nil, err
	} else if !found {
		return http.StatusNotFound, nil, errors.New("page does not exist")
	}
	commits, err := wikiRepo.Log(c.Request().Context(), git.RefsHeads+branch, git.LogOptions{MaxCount: 1, Path: name + ".md"})
	if err != nil || len(commits) == 0 {
		logger.Error("Failed to get last commit of wiki page", "repoID", repo.ID, "pageName", name, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "get last commit")
	}
	return http.StatusOK, &repoWikiPageSource{Name: name, Content: string(content), Revision: commits[0].ID.String()}, nil
}

type repoWikiPageRequest struct {
	// OldTitle is the page being changed, and is left out for a new page.
	OldTitle string `json:"oldTitle"`
	Title    string `json:"title"`
	Content  string `json:"content"`
	Message  string `json:"message"`
	// Revision is the page revision the client read, i.e., the commit that
	// last changed the page. A write with a revision that is no longer
	// current is refused with 409 and the latest page state. It is left out
	// by old clients, which keep the last-write-wins behavior.
	Revision string `json:"revision"`
}

// repoWikiConflict is the 409 answer to a write whose revision precondition
// failed. The current page state lets the client merge its changes and retry
// with the new revision.
type repoWikiConflict struct {
	Error string `json:"error"`
	// Revision is the current revision of the page now.
	Revision string `json:"revision"`
	// Name is the current page name, which may have changed by a rename.
	Name string `json:"name"`
	// Content is the current page body to merge against.
	Content string `json:"content,omitempty"`
	// Deleted is true when the page was deleted and no successor was found.
	Deleted bool `json:"deleted,omitempty"`
}

// wikiConflictResponse maps a revision conflict to the 409 response the
// client uses to merge.
func wikiConflictResponse(l i18n.Locale, conflict database.ErrWikiRevisionConflict) (int, any, error) {
	messageKey := "repo::wiki.page_changed_while_editing"
	if conflict.Deleted {
		messageKey = "repo::wiki.page_deleted_while_editing"
	}
	return http.StatusConflict, &repoWikiConflict{
		Error:    l.Tr(messageKey, "name", conflict.Name),
		Revision: conflict.Revision,
		Name:     conflict.Name,
		Content:  conflict.Content,
		Deleted:  conflict.Deleted,
	}, nil
}

// wikiPageRequestError returns the response for a request that has no title or
// content, or nil. It trims the title.
func wikiPageRequestError(l i18n.Locale, req *repoWikiPageRequest) *bindingErrorResponse {
	req.Title = strings.TrimSpace(req.Title)
	if database.CleanWikiPageName(req.Title) == "" {
		msg := l.Tr("repo::wiki.page_title") + l.Tr("form::require_error")
		return &bindingErrorResponse{Fields: fieldErrors{"title": &msg}}
	}
	if strings.TrimSpace(req.Content) == "" {
		msg := l.Tr("repo::wiki.page_content") + l.Tr("form::require_error")
		return &bindingErrorResponse{Fields: fieldErrors{"content": &msg}}
	}
	return nil
}

type repoWikiPageResult struct {
	// Name is the name the page was saved under.
	Name string `json:"name"`
}

func postRepoWikiPage(c flamego.Context, logger *logx.Logger, l i18n.Locale, viewer *database.User, repoCtx *repoContext, req repoWikiPageRequest) (statusCode int, resp any, err error) {
	if resp := wikiPageRequestError(l, &req); resp != nil {
		return http.StatusBadRequest, resp, nil
	}
	repo := repoCtx.Repo
	if err = repo.AddWikiPage(c.Request().Context(), viewer, req.Title, req.Content, req.Message); err != nil {
		if database.IsErrWikiAlreadyExist(err) {
			msg := l.Tr("repo::wiki.page_already_exists")
			return http.StatusUnprocessableEntity, &bindingErrorResponse{Fields: fieldErrors{"title": &msg}}, nil
		}
		logger.Error("Failed to add wiki page", "repoID", repo.ID, "pageTitle", req.Title, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "add page")
	}
	return http.StatusCreated, &repoWikiPageResult{Name: database.CleanWikiPageName(req.Title)}, nil
}

func patchRepoWikiPage(c flamego.Context, logger *logx.Logger, l i18n.Locale, viewer *database.User, repoCtx *repoContext, req repoWikiPageRequest) (statusCode int, resp any, err error) {
	if resp := wikiPageRequestError(l, &req); resp != nil {
		return http.StatusBadRequest, resp, nil
	}
	repo := repoCtx.Repo
	if !repo.HasWikiPages(c.Request().Context()) {
		return http.StatusNotFound, nil, errors.New("page does not exist")
	}
	// Clients that do not send a revision keep the legacy behavior, including
	// the 404 when the page they edit is gone. With a revision, the atomic
	// compare inside the write is authoritative: a rename or delete since the
	// read is reported as a 409 with the current page state instead of a 404.
	if req.Revision == "" {
		_, _, commit, err := openWiki(c, repo)
		if err != nil {
			logger.Error("Failed to open wiki", "repoID", repo.ID, "error", err)
			return http.StatusInternalServerError, nil, err
		}
		_, found, err := readWikiPage(c, commit, database.CleanWikiPageName(req.OldTitle))
		if err != nil {
			logger.Error("Failed to read wiki page", "repoID", repo.ID, "oldPageTitle", req.OldTitle, "error", err)
			return http.StatusInternalServerError, nil, err
		} else if !found {
			return http.StatusNotFound, nil, errors.New("page does not exist")
		}
	}

	if err = repo.EditWikiPage(c.Request().Context(), viewer, req.OldTitle, req.Title, req.Content, req.Message, req.Revision); err != nil {
		if conflict, ok := database.IsErrWikiRevisionConflict(err); ok {
			return wikiConflictResponse(l, conflict)
		}
		if database.IsErrWikiAlreadyExist(err) {
			msg := l.Tr("repo::wiki.page_already_exists")
			return http.StatusUnprocessableEntity, &bindingErrorResponse{Fields: fieldErrors{"title": &msg}}, nil
		}
		logger.Error("Failed to edit wiki page", "repoID", repo.ID, "oldPageTitle", req.OldTitle, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "edit page")
	}
	return http.StatusOK, &repoWikiPageResult{Name: database.CleanWikiPageName(req.Title)}, nil
}

func deleteRepoWikiPage(c flamego.Context, logger *logx.Logger, l i18n.Locale, viewer *database.User, repoCtx *repoContext) (statusCode int, resp any, err error) {
	repo := repoCtx.Repo
	if !repo.HasWikiPages(c.Request().Context()) {
		return http.StatusNotFound, nil, errors.New("page does not exist")
	}
	name := wikiPageName(c)
	// The revision is optional. With one, the atomic compare in the delete
	// reports a concurrent edit, rename, or deletion as a 409. Without one,
	// the legacy behavior keeps the 404 for a page that is already gone.
	revision := c.Query("revision")
	if revision == "" {
		_, _, commit, err := openWiki(c, repo)
		if err != nil {
			logger.Error("Failed to open wiki", "repoID", repo.ID, "error", err)
			return http.StatusInternalServerError, nil, err
		}
		_, found, err := readWikiPage(c, commit, name)
		if err != nil {
			logger.Error("Failed to read wiki page", "repoID", repo.ID, "pageName", name, "error", err)
			return http.StatusInternalServerError, nil, err
		} else if !found {
			return http.StatusNotFound, nil, errors.New("page does not exist")
		}
	}
	if err = repo.DeleteWikiPage(c.Request().Context(), viewer, name, revision); err != nil {
		if conflict, ok := database.IsErrWikiRevisionConflict(err); ok {
			return wikiConflictResponse(l, conflict)
		}
		logger.Error("Failed to delete wiki page", "repoID", repo.ID, "pageName", name, "error", err)
		return http.StatusInternalServerError, nil, errors.Wrap(err, "delete page")
	}
	return http.StatusNoContent, nil, nil
}
