package api

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// The versioned pull-request API (W3.19).
//
// The paths are the Pull requests family of
// docs/architecture/urls-and-identifiers.md section 3 — `/pulls`,
// `/pulls/{number}`, `/files`, `/comments`, `/reviews`, `/merge`,
// `/mergeability` — plus the compare family (`/compare/{base}...{head}`),
// a `/diff` sibling of `/files`, and hyphenated `/auto-merge` and
// `/merge-queue` for the automation state.
//
// # The transport decides nothing
//
// As with issues, the repository resolution asks for `repository.LevelNone`
// and exists only to turn a name into a row; every access question is
// answered by the pull-request services through the same repository service
// the browser and the Git transports call. Resolution still refuses a
// repository the caller may not see, which is what makes every endpoint
// here — reads and writes alike — answer an anonymous caller on a private
// repository with the same not-found as a repository that does not exist.
//
// # Writes resolve before they authenticate
//
// A state-changing handler resolves the repository first and only then
// demands a session and its CSRF token. The order is the acceptance rule:
// an anonymous write against a private repository is a 404, never a 401
// that confirms the repository exists. On a repository the caller may see,
// a missing session is a 401 and a missing or wrong CSRF token a 403,
// verified before the body is read or the service is called.
//
// # Merge endpoints name the head they reviewed
//
// A merge is non-idempotent, so `PUT .../merge` requires the caller's
// `head_oid`: the explicit-head half of the contract note in the phase 3
// roadmap. A head that has moved since the caller read it is a 409, not a
// merge of code nobody named. Auto-merge and merge-queue scheduling accept
// the same pin optionally, because the pending action re-evaluates the
// pull request when the worker reaches it.

// PullRequestLifecycleService is the lifecycle half of the API's dependency:
// creation, reads, edits, reviews, review threads, and check-run reads.
type PullRequestLifecycleService interface {
	Create(context.Context, pullrequest.CreateInput) (pullrequest.PullRequest, error)
	Get(context.Context, pullrequest.GetInput) (pullrequest.PullRequest, error)
	List(context.Context, pullrequest.ListInput) (pullrequest.Page, error)
	Edit(context.Context, pullrequest.EditInput) (pullrequest.PullRequest, error)
	Close(context.Context, pullrequest.CloseInput) (pullrequest.PullRequest, error)
	Reopen(context.Context, pullrequest.ReopenInput) (pullrequest.PullRequest, error)
	ReadyForReview(context.Context, pullrequest.SetDraftInput) (pullrequest.PullRequest, error)
	ConvertToDraft(context.Context, pullrequest.SetDraftInput) (pullrequest.PullRequest, error)
	SubmitReview(context.Context, pullrequest.SubmitReviewInput) (pullrequest.Review, error)
	ListReviews(context.Context, pullrequest.GetInput) (pullrequest.ReviewSummary, error)
	CreateReviewThread(context.Context, pullrequest.CreateReviewThreadInput) (pullrequest.ReviewThread, error)
	ListReviewThreads(context.Context, pullrequest.ListReviewThreadsInput) ([]pullrequest.ReviewThread, error)
	ReplyToReviewThread(context.Context, pullrequest.ReplyToReviewThreadInput) (pullrequest.ReviewComment, error)
	EditReviewComment(context.Context, pullrequest.EditReviewCommentInput) (pullrequest.ReviewComment, error)
	DeleteReviewComment(context.Context, pullrequest.DeleteReviewCommentInput) error
	ResolveReviewThread(context.Context, pullrequest.SetReviewThreadResolutionInput) error
	UnresolveReviewThread(context.Context, pullrequest.SetReviewThreadResolutionInput) error
	ListCheckRuns(context.Context, pullrequest.GetInput) ([]pullrequest.CheckRun, error)
}

// PullRequestComparisonService resolves and compares two branch refs for
// the compare preview and, inside the lifecycle service, for creation.
type PullRequestComparisonService interface {
	Compare(context.Context, pullrequest.CompareInput) (pullrequest.Comparison, error)
}

// PullRequestDiffService serves the bounded diff pages the web files view
// and this API share, so both surfaces honor the same caps and truncation
// metadata by construction.
type PullRequestDiffService interface {
	Page(context.Context, pullrequest.DiffPageInput) (pullrequest.DiffPage, error)
	File(context.Context, pullrequest.DiffFileInput) (platformgit.DiffFile, error)
}

// PullRequestMergeService is the merge half: the merge itself, the
// mergeability read model, and the auto-merge / merge-queue automation.
type PullRequestMergeService interface {
	Merge(context.Context, pullrequest.MergeInput) (pullrequest.PullRequest, error)
	EnableAutoMerge(context.Context, pullrequest.ScheduleMergeInput) error
	DisableAutoMerge(context.Context, pullrequest.DisableAutoMergeInput) error
	EnqueueMerge(context.Context, pullrequest.ScheduleMergeInput) (string, error)
	Mergeability(context.Context, pullrequest.GetInput) (pullrequest.Mergeability, error)
	AutomationState(context.Context, pullrequest.GetInput) (pullrequest.MergeAutomationState, error)
}

// PullRequestServices bundles the pull-request use cases this transport
// needs, one field per service so the wiring states which instance answers
// which question.
type PullRequestServices struct {
	Lifecycle  PullRequestLifecycleService
	Comparison PullRequestComparisonService
	Diff       PullRequestDiffService
	Merge      PullRequestMergeService
}

type pullRequestAPI struct {
	accounts     AccountService
	owners       RepositoryOwnerLookup
	repositories RepositoryService
	services     PullRequestServices
}

// RegisterPullRequests adds the pull-request endpoints to mux.
func RegisterPullRequests(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup, repositories RepositoryService, services PullRequestServices) {
	a := &pullRequestAPI{accounts: accounts, owners: owners, repositories: repositories, services: services}
	const base = "/api/v1/repos/{owner}/{repo}"
	mux.HandleFunc("GET "+base+"/pulls", a.list)
	mux.HandleFunc("POST "+base+"/pulls", a.create)
	mux.HandleFunc("GET "+base+"/pulls/{number}", a.get)
	mux.HandleFunc("PATCH "+base+"/pulls/{number}", a.update)
	mux.HandleFunc("GET "+base+"/compare", a.compare)
	mux.HandleFunc("GET "+base+"/compare/{basehead...}", a.compare)
	mux.HandleFunc("GET "+base+"/pulls/{number}/diff", a.diff)
	mux.HandleFunc("GET "+base+"/pulls/{number}/files", a.files)
	mux.HandleFunc("GET "+base+"/pulls/{number}/files/{path...}", a.file)
	mux.HandleFunc("GET "+base+"/pulls/{number}/reviews", a.listReviews)
	mux.HandleFunc("POST "+base+"/pulls/{number}/reviews", a.createReview)
	mux.HandleFunc("GET "+base+"/pulls/{number}/reviews/{review_id}", a.getReview)
	mux.HandleFunc("GET "+base+"/pulls/{number}/comments", a.listThreads)
	mux.HandleFunc("POST "+base+"/pulls/{number}/comments", a.createThread)
	mux.HandleFunc("POST "+base+"/pulls/{number}/comments/{thread_id}/replies", a.replyToThread)
	mux.HandleFunc("PATCH "+base+"/pulls/{number}/comments/{comment_id}", a.editComment)
	mux.HandleFunc("DELETE "+base+"/pulls/{number}/comments/{comment_id}", a.deleteComment)
	mux.HandleFunc("POST "+base+"/pulls/{number}/threads/{thread_id}/resolve", a.resolveThread)
	mux.HandleFunc("POST "+base+"/pulls/{number}/threads/{thread_id}/unresolve", a.unresolveThread)
	mux.HandleFunc("GET "+base+"/pulls/{number}/check-runs", a.listCheckRuns)
	mux.HandleFunc("PUT "+base+"/pulls/{number}/merge", a.merge)
	mux.HandleFunc("POST "+base+"/pulls/{number}/merge", a.merge)
	mux.HandleFunc("GET "+base+"/pulls/{number}/mergeability", a.mergeability)
	mux.HandleFunc("GET "+base+"/pulls/{number}/auto-merge", a.autoMergeState)
	mux.HandleFunc("PUT "+base+"/pulls/{number}/auto-merge", a.enableAutoMerge)
	mux.HandleFunc("POST "+base+"/pulls/{number}/auto-merge", a.enableAutoMerge)
	mux.HandleFunc("DELETE "+base+"/pulls/{number}/auto-merge", a.disableAutoMerge)
	mux.HandleFunc("GET "+base+"/pulls/{number}/merge-queue", a.queueState)
	mux.HandleFunc("POST "+base+"/pulls/{number}/merge-queue", a.enqueue)
}

// pullRequestRequest is one resolved request: the repository row, its
// owner's account, and the caller's principal.
type pullRequestRequest struct {
	row       repository.Repository
	ownerName string
	principal repository.Principal
	users     *pullRequestUsers
}

// resolve turns the path into a repository row and the caller's principal,
// on the issue surface's terms: no level is enforced here, and a repository
// the caller may not see is a not-found.
func (a *pullRequestAPI) resolve(w http.ResponseWriter, r *http.Request) (pullRequestRequest, bool) {
	row, owner, _, ok := resolveRepository(w, r, a.accounts, a.owners, a.repositories, repository.LevelNone)
	if !ok {
		return pullRequestRequest{}, false
	}
	return pullRequestRequest{
		row: row, ownerName: owner.Username,
		principal: principalFor(viewer(r, a.accounts)),
		users:     &pullRequestUsers{owners: a.owners, cache: map[string]*issueUser{}},
	}, true
}

// resolveNumber is resolve plus the pull-request number from the path. A
// number that is not a positive integer is a not-found, for the reason the
// issue surface gives.
func (a *pullRequestAPI) resolveNumber(w http.ResponseWriter, r *http.Request) (pullRequestRequest, int64, bool) {
	req, ok := a.resolve(w, r)
	if !ok {
		return pullRequestRequest{}, 0, false
	}
	number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	if err != nil || number < 1 {
		writeAPINotFound(w)
		return pullRequestRequest{}, 0, false
	}
	return req, number, true
}

// authorizeWrite demands the session and CSRF token a state-changing
// request carries, after the repository has resolved. It returns the
// authenticated account, whose identity the merge endpoints record.
func (a *pullRequestAPI) authorizeWrite(w http.ResponseWriter, r *http.Request, req *pullRequestRequest) (identityUser, bool) {
	user, digest, ok := requireSession(w, r, a.accounts)
	if !ok || !requireCSRF(w, r, digest) {
		return identityUser{}, false
	}
	req.principal = principalFor(user)
	return identityUser{ID: user.ID, Username: user.Username, Email: user.Email}, true
}

// identityUser is the slice of the session account the handlers record.
type identityUser struct {
	ID       string
	Username string
	Email    string
}

// pullRequestUsers resolves account identifiers to the login shape a
// response carries, once per distinct account per request. The domain
// stores identifiers; a deleted account resolves to nil and renders as
// JSON null, the same distinction the issue surface draws.
type pullRequestUsers struct {
	owners RepositoryOwnerLookup
	cache  map[string]*issueUser
}

func (u *pullRequestUsers) user(ctx context.Context, id string) *issueUser {
	if id == "" {
		return nil
	}
	if cached, found := u.cache[id]; found {
		return cached
	}
	var resolved *issueUser
	if account, err := u.owners.AccountByID(ctx, id); err == nil && account.Username != "" {
		resolved = &issueUser{Login: account.Username}
	}
	u.cache[id] = resolved
	return resolved
}

// pullRequestRefResponse is one side of a pull request. Repository is null
// when the caller may not read the head repository: the ref and object ID
// are part of the pull request a base reader already sees, but the fork's
// name is not theirs to learn.
type pullRequestRefResponse struct {
	Ref        string          `json:"ref"`
	OID        string          `json:"oid"`
	Label      string          `json:"label"`
	Repository *repositoryLink `json:"repository"`
}

// pullRequestResponse is one pull request. No internal identifier appears:
// the number is the identity, as on the issue surface.
type pullRequestResponse struct {
	Number         int64                  `json:"number"`
	Title          string                 `json:"title"`
	Body           string                 `json:"body"`
	State          string                 `json:"state"`
	Draft          bool                   `json:"draft"`
	User           *issueUser             `json:"user"`
	Base           pullRequestRefResponse `json:"base"`
	Head           pullRequestRefResponse `json:"head"`
	MergeBaseOID   string                 `json:"merge_base_oid"`
	Merged         bool                   `json:"merged"`
	MergeMethod    *string                `json:"merge_method"`
	MergeCommitOID *string                `json:"merge_commit_oid"`
	MergedAt       *string                `json:"merged_at"`
	MergedBy       *issueUser             `json:"merged_by"`
	ClosedAt       *string                `json:"closed_at"`
	ClosedBy       *issueUser             `json:"closed_by"`
	CreatedAt      string                 `json:"created_at"`
	UpdatedAt      string                 `json:"updated_at"`
	Version        int                    `json:"version"`
}

func (a *pullRequestAPI) newPullRequestResponse(ctx context.Context, req pullRequestRequest, pr pullrequest.PullRequest) pullRequestResponse {
	baseLink := &repositoryLink{Owner: req.ownerName, Name: req.row.Name}
	headLink := a.headRepositoryLink(ctx, req, pr)
	headLabel := pr.HeadRef
	if headLink != nil && pr.HeadRepositoryID != "" && pr.HeadRepositoryID != req.row.ID {
		headLabel = headLink.Owner + ":" + pr.HeadRef
	}
	response := pullRequestResponse{
		Number: pr.Number, Title: pr.Title, Body: pr.Body,
		State: string(pr.State), Draft: pr.Draft,
		User: req.users.user(ctx, pr.AuthorID),
		Base: pullRequestRefResponse{
			Ref: pr.BaseRef, OID: pr.ResolvedBaseOID, Label: pr.BaseRef, Repository: baseLink,
		},
		Head: pullRequestRefResponse{
			Ref: pr.HeadRef, OID: pr.ResolvedHeadOID, Label: headLabel, Repository: headLink,
		},
		MergeBaseOID: pr.MergeBaseOID,
		Merged:       pr.State == pullrequest.StateMerged,
		MergedBy:     req.users.user(ctx, pr.MergedBy),
		ClosedBy:     req.users.user(ctx, pr.ClosedBy),
		CreatedAt:    formatIssueTime(pr.CreatedAt),
		UpdatedAt:    formatIssueTime(pr.UpdatedAt),
		Version:      pr.Version,
	}
	if pr.MergeMethod != "" {
		method := string(pr.MergeMethod)
		response.MergeMethod = &method
	}
	if pr.MergeCommitOID != "" {
		response.MergeCommitOID = &pr.MergeCommitOID
	}
	response.MergedAt = formatOptionalTime(pr.MergedAt)
	response.ClosedAt = formatOptionalTime(pr.ClosedAt)
	return response
}

// headRepositoryLink names the head repository when the caller may read
// it, and returns nil otherwise.
func (a *pullRequestAPI) headRepositoryLink(ctx context.Context, req pullRequestRequest, pr pullrequest.PullRequest) *repositoryLink {
	if pr.HeadRepositoryID == "" || pr.HeadRepositoryID == req.row.ID {
		return &repositoryLink{Owner: req.ownerName, Name: req.row.Name}
	}
	resolver, ok := a.repositories.(interface {
		ResolveByID(context.Context, repository.Principal, string) (repository.Repository, repository.Level, error)
	})
	if !ok {
		return nil
	}
	row, _, err := resolver.ResolveByID(ctx, req.principal, pr.HeadRepositoryID)
	if err != nil {
		return nil
	}
	ownerID := row.OrganizationID
	if ownerID == "" {
		ownerID = row.OwnerID
	}
	account, err := a.owners.AccountByID(ctx, ownerID)
	if err != nil || account.Username == "" {
		return nil
	}
	return &repositoryLink{Owner: account.Username, Name: row.Name}
}

func formatOptionalTime(at *time.Time) *string {
	if at == nil {
		return nil
	}
	formatted := formatIssueTime(*at)
	return &formatted
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// decodePullRequestJSON reads a body-bearing request. The bound is the
// domain body limit plus room for the surrounding JSON, on the issue
// surface's terms; unknown fields are refused by name.
func decodePullRequestJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	return decodeJSONWithLimit(w, r, target, pullrequest.MaxBodyLength+4096)
}

// decodeOptionalPullRequestJSON is decodePullRequestJSON for the
// scheduling endpoints, whose every field is optional: an empty body is
// a request for the defaults, not malformed JSON.
func decodeOptionalPullRequestJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	if r.ContentLength == 0 {
		return true
	}
	return decodePullRequestJSON(w, r, target)
}

func (a *pullRequestAPI) list(w http.ResponseWriter, r *http.Request) {
	req, ok := a.resolve(w, r)
	if !ok {
		return
	}
	page, err := parsePagination(r)
	if err != nil {
		writeValidationError(w, err)
		return
	}
	// The list defaults to open, as GitHub's does; the service validates
	// the value, so an unknown state is refused by the shared rule.
	state := r.URL.Query().Get("state")
	if state == "" {
		state = string(pullrequest.StateOpen)
	}
	authorID := ""
	if author := r.URL.Query().Get("author"); author != "" {
		account, err := a.owners.OwnerByUsername(r.Context(), author)
		if err != nil {
			// An author who does not exist has opened nothing. The
			// repository's visibility was already decided by the
			// resolution above, so the empty page discloses nothing.
			writeAPIJSON(w, http.StatusOK, false, []pullRequestResponse{})
			return
		}
		authorID = account.ID
	}
	found, err := a.listAtOffset(r, req, pullrequest.ListInput{
		Actor: req.principal, RepositoryID: req.row.ID,
		State: pullrequest.State(state), AuthorID: authorID,
		BaseRef: r.URL.Query().Get("base_ref"),
	}, page)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	items := make([]pullRequestResponse, 0, len(found.PullRequests))
	for _, pr := range found.PullRequests {
		items = append(items, a.newPullRequestResponse(r.Context(), req, pr))
	}
	if link := linkHeader(r, page, found.HasMore); link != "" {
		w.Header().Set("Link", link)
	}
	writeAPIJSON(w, http.StatusOK, false, items)
}

// listAtOffset returns one page at an offset, walking the store's keyset
// cursor on the same terms as the issue list.
func (a *pullRequestAPI) listAtOffset(r *http.Request, req pullRequestRequest, input pullrequest.ListInput, page pagination) (pullrequest.Page, error) {
	wanted := page.offset() + page.perPage
	collected := pullrequest.Page{PullRequests: []pullrequest.PullRequest{}}
	var cursor *pullrequest.Cursor
	for {
		input.Limit = pullrequest.MaxPageSize
		input.Before = cursor
		found, err := a.services.Lifecycle.List(r.Context(), input)
		if err != nil {
			return pullrequest.Page{}, err
		}
		collected.PullRequests = append(collected.PullRequests, found.PullRequests...)
		if !found.HasMore || found.Next == nil || len(collected.PullRequests) >= wanted {
			collected.HasMore = found.HasMore
			break
		}
		cursor = found.Next
	}
	if page.offset() >= len(collected.PullRequests) {
		collected.PullRequests = []pullrequest.PullRequest{}
		return collected, nil
	}
	if page.offset() > 0 {
		collected.PullRequests = collected.PullRequests[page.offset():]
	}
	if len(collected.PullRequests) > page.perPage {
		collected.HasMore = true
		collected.PullRequests = collected.PullRequests[:page.perPage]
	} else if len(collected.PullRequests) < wanted {
		collected.HasMore = false
	}
	return collected, nil
}

// pullRequestCreateBody is the accepted create request. `base`/`head` are
// the GitHub spellings and `base_ref`/`head_ref` the explicit ones; naming
// both with different values is a validation error rather than a coin flip.
type pullRequestCreateBody struct {
	Title     string `json:"title"`
	Body      string `json:"body"`
	Base      string `json:"base"`
	BaseRef   string `json:"base_ref"`
	Head      string `json:"head"`
	HeadRef   string `json:"head_ref"`
	HeadOwner string `json:"head_owner"`
	HeadRepo  string `json:"head_repo"`
	Draft     bool   `json:"draft"`
}

func (a *pullRequestAPI) create(w http.ResponseWriter, r *http.Request) {
	req, ok := a.resolve(w, r)
	if !ok {
		return
	}
	if _, ok := a.authorizeWrite(w, r, &req); !ok {
		return
	}
	var body pullRequestCreateBody
	if !decodePullRequestJSON(w, r, &body) {
		return
	}
	baseRef, headRef, ok := mergeRefSpellings(w, body.Base, body.BaseRef, body.Head, body.HeadRef)
	if !ok {
		return
	}
	headOwner, headBranch := splitQualifiedHead(headRef)
	if body.HeadOwner != "" {
		headOwner = body.HeadOwner
	}
	if baseRef == "" || headBranch == "" {
		writeError(w, http.StatusUnprocessableEntity,
			"a pull request must name a base ref and a head ref")
		return
	}
	headRepositoryID, ok := a.resolveHeadRepository(w, r, req, headOwner, body.HeadRepo)
	if !ok {
		return
	}
	created, err := a.services.Lifecycle.Create(r.Context(), pullrequest.CreateInput{
		Actor: req.principal, RepositoryID: req.row.ID,
		BaseRepositoryID: req.row.ID, HeadRepositoryID: headRepositoryID,
		BaseRef: baseRef, HeadRef: headBranch,
		Title: body.Title, Body: body.Body, Draft: body.Draft,
		Request: requestContextFor(r),
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	w.Header().Set("Location", pullRequestLocation(r, created.Number))
	writeAPIJSON(w, http.StatusCreated, false, a.newPullRequestResponse(r.Context(), req, created))
}

func (a *pullRequestAPI) get(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	pr, err := a.services.Lifecycle.Get(r.Context(), pullrequest.GetInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	response := a.newPullRequestResponse(r.Context(), req, pr)
	if err := WriteConditionalJSON(w, r, http.StatusOK, pr.UpdatedAt, response); err != nil {
		writeDomainError(w, err)
	}
}

// pullRequestPatch is the accepted update request. Every field is a
// pointer: absent and set-to-empty are different requests.
type pullRequestPatch struct {
	Title   *string `json:"title"`
	Body    *string `json:"body"`
	State   *string `json:"state"`
	Draft   *bool   `json:"draft"`
	Base    *string `json:"base"`
	BaseRef *string `json:"base_ref"`
	// Version is the version the client read. It is required whenever the
	// request changes the title, body, or base ref, on the issue surface's
	// optimistic-concurrency terms.
	Version *int `json:"version"`
}

func (a *pullRequestAPI) update(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	if _, ok := a.authorizeWrite(w, r, &req); !ok {
		return
	}
	var patch pullRequestPatch
	if !decodePullRequestJSON(w, r, &patch) {
		return
	}
	if ifMatch := r.Header.Get("If-Match"); ifMatch != "" {
		current, err := a.services.Lifecycle.Get(r.Context(), pullrequest.GetInput{
			Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		currentResponse := a.newPullRequestResponse(r.Context(), req, current)
		currentTag, err := StrongETag(current.UpdatedAt, currentResponse)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if err := CheckIfMatch(ifMatch, currentTag); err != nil {
			WriteAPIError(w, http.StatusPreconditionFailed, "the resource has changed since it was read")
			return
		}
	}
	updated, ok := a.applyPatch(w, r, req, number, patch)
	if !ok {
		return
	}
	writeAPIJSON(w, http.StatusOK, false, a.newPullRequestResponse(r.Context(), req, updated))
}

// applyPatch performs one update. The text/base edit runs first, guarded
// by the version the client read; the draft and state transitions follow,
// each a no-op when the pull request already agrees. Every refusal that
// can be known before a write is checked before the first write, so a
// rejected patch does not half-apply.
func (a *pullRequestAPI) applyPatch(w http.ResponseWriter, r *http.Request, req pullRequestRequest, number int64, patch pullRequestPatch) (pullrequest.PullRequest, bool) {
	if patch.Title == nil && patch.Body == nil && patch.State == nil && patch.Draft == nil &&
		patch.Base == nil && patch.BaseRef == nil {
		writeError(w, http.StatusUnprocessableEntity, "a patch must name a title, a body, a state, a draft flag, or a base ref")
		return pullrequest.PullRequest{}, false
	}
	if patch.Base != nil && patch.BaseRef != nil && *patch.Base != *patch.BaseRef {
		writeError(w, http.StatusUnprocessableEntity, "base and base_ref name different refs")
		return pullrequest.PullRequest{}, false
	}
	current, err := a.services.Lifecycle.Get(r.Context(), pullrequest.GetInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
	})
	if err != nil {
		writeDomainError(w, err)
		return pullrequest.PullRequest{}, false
	}
	if patch.State != nil {
		wanted := pullrequest.State(*patch.State)
		if wanted != pullrequest.StateOpen && wanted != pullrequest.StateClosed {
			writeError(w, http.StatusUnprocessableEntity, "state must be open or closed")
			return pullrequest.PullRequest{}, false
		}
		if wanted != current.State && current.State == pullrequest.StateMerged {
			writeDomainError(w, pullrequest.ErrAlreadyInState)
			return pullrequest.PullRequest{}, false
		}
	}
	if patch.Draft != nil && *patch.Draft != current.Draft && current.State == pullrequest.StateMerged {
		writeDomainError(w, pullrequest.ErrAlreadyMerged)
		return pullrequest.PullRequest{}, false
	}

	editsText := patch.Title != nil || patch.Body != nil || patch.Base != nil || patch.BaseRef != nil
	if editsText {
		if patch.Version == nil || *patch.Version < 1 {
			writeError(w, http.StatusUnprocessableEntity,
				"a patch that changes the title, body, or base ref must name the version it read")
			return pullrequest.PullRequest{}, false
		}
		baseRef := patch.BaseRef
		if baseRef == nil {
			baseRef = patch.Base
		}
		current, err = a.services.Lifecycle.Edit(r.Context(), pullrequest.EditInput{
			Actor: req.principal, RepositoryID: req.row.ID, Number: number,
			Title: patch.Title, Body: patch.Body, BaseRef: baseRef,
			ExpectedVersion: *patch.Version, Request: requestContextFor(r),
		})
		if err != nil {
			writeDomainError(w, err)
			return pullrequest.PullRequest{}, false
		}
	}
	if patch.Draft != nil && *patch.Draft != current.Draft {
		input := pullrequest.SetDraftInput{
			Actor: req.principal, RepositoryID: req.row.ID, Number: number,
			Request: requestContextFor(r),
		}
		if *patch.Draft {
			current, err = a.services.Lifecycle.ConvertToDraft(r.Context(), input)
		} else {
			current, err = a.services.Lifecycle.ReadyForReview(r.Context(), input)
		}
		if err != nil {
			writeDomainError(w, err)
			return pullrequest.PullRequest{}, false
		}
	}
	if patch.State != nil && pullrequest.State(*patch.State) != current.State {
		input := pullrequest.CloseInput{
			Actor: req.principal, RepositoryID: req.row.ID, Number: number,
			Request: requestContextFor(r),
		}
		if *patch.State == string(pullrequest.StateClosed) {
			current, err = a.services.Lifecycle.Close(r.Context(), input)
		} else {
			current, err = a.services.Lifecycle.Reopen(r.Context(), input)
		}
		if err != nil {
			writeDomainError(w, err)
			return pullrequest.PullRequest{}, false
		}
	}
	return current, true
}

func pullRequestLocation(r *http.Request, number int64) string {
	return "/api/v1/repos/" + r.PathValue("owner") + "/" + r.PathValue("repo") +
		"/pulls/" + strconv.FormatInt(number, 10)
}

// mergeRefSpellings folds the GitHub and explicit ref spellings into one
// pair, refusing a request that names both differently.
func mergeRefSpellings(w http.ResponseWriter, base, baseRef, head, headRef string) (string, string, bool) {
	if base != "" && baseRef != "" && base != baseRef {
		writeError(w, http.StatusUnprocessableEntity, "base and base_ref name different refs")
		return "", "", false
	}
	if head != "" && headRef != "" && head != headRef {
		writeError(w, http.StatusUnprocessableEntity, "head and head_ref name different refs")
		return "", "", false
	}
	if baseRef == "" {
		baseRef = base
	}
	if headRef == "" {
		headRef = head
	}
	return baseRef, headRef, true
}

// splitQualifiedHead splits a fork-qualified head (`owner:branch`) into its
// owner and branch. A branch name cannot contain a colon, so the split is
// unambiguous.
func splitQualifiedHead(head string) (owner, branch string) {
	if qualified, rest, found := strings.Cut(head, ":"); found {
		return qualified, rest
	}
	return "", head
}

// resolveHeadRepository turns a head owner/repository pair into a
// repository identifier. An empty owner is the base repository itself; an
// owner without a repository name names that owner's repository of the
// same name as the base, which is the fork convention. Anything the caller
// may not read is the same not-found as a repository that does not exist.
func (a *pullRequestAPI) resolveHeadRepository(w http.ResponseWriter, r *http.Request, req pullRequestRequest, headOwner, headRepo string) (string, bool) {
	if headOwner == "" && headRepo == "" {
		return req.row.ID, true
	}
	if headOwner == "" {
		headOwner = req.ownerName
	}
	if headRepo == "" {
		headRepo = req.row.Name
	}
	if err := repository.ValidateName(headRepo); err != nil {
		writeAPINotFound(w)
		return "", false
	}
	owner, err := a.owners.OwnerByUsername(r.Context(), headOwner)
	if err != nil {
		writeAPINotFound(w)
		return "", false
	}
	var row repository.Repository
	if owner.IsOrganization {
		resolver, ok := a.repositories.(interface {
			ResolveOrganization(context.Context, repository.Principal, string, string) (repository.Repository, repository.Level, error)
		})
		if !ok {
			writeAPINotFound(w)
			return "", false
		}
		row, _, err = resolver.ResolveOrganization(r.Context(), req.principal, owner.ID, headRepo)
	} else {
		row, _, err = a.repositories.Resolve(r.Context(), req.principal, owner.ID, headRepo)
	}
	if err != nil {
		writeAPINotFound(w)
		return "", false
	}
	return row.ID, true
}

// compareResponse is one branch comparison preview. Files carry metadata
// only; the patches are the diff endpoint's, under the same caps.
type compareResponse struct {
	BaseRef      string                 `json:"base_ref"`
	HeadRef      string                 `json:"head_ref"`
	BaseOID      string                 `json:"base_oid"`
	HeadOID      string                 `json:"head_oid"`
	MergeBaseOID string                 `json:"merge_base_oid"`
	AheadBy      int64                  `json:"ahead_by"`
	TotalCommits int64                  `json:"total_commits"`
	ChangedFiles int                    `json:"changed_files"`
	Additions    int                    `json:"additions"`
	Deletions    int                    `json:"deletions"`
	Truncated    bool                   `json:"truncated"`
	Files        []platformgit.DiffFile `json:"files"`
}

func (a *pullRequestAPI) compare(w http.ResponseWriter, r *http.Request) {
	req, ok := a.resolve(w, r)
	if !ok {
		return
	}
	baseRef, headRef := r.URL.Query().Get("base_ref"), r.URL.Query().Get("head_ref")
	if baseRef == "" {
		baseRef = r.URL.Query().Get("base")
	}
	if headRef == "" {
		headRef = r.URL.Query().Get("head")
	}
	if basehead := r.PathValue("basehead"); basehead != "" {
		base, head, found := strings.Cut(basehead, "...")
		if !found || base == "" || head == "" {
			writeError(w, http.StatusUnprocessableEntity, "a comparison names base and head as {base}...{head}")
			return
		}
		baseRef, headRef = base, head
	}
	headOwner, headBranch := splitQualifiedHead(headRef)
	if baseRef == "" || headBranch == "" {
		writeError(w, http.StatusUnprocessableEntity,
			"a comparison must name a base ref and a head ref")
		return
	}
	if owner := r.URL.Query().Get("head_owner"); owner != "" {
		headOwner = owner
	}
	headRepositoryID, ok := a.resolveHeadRepository(w, r, req, headOwner, r.URL.Query().Get("head_repo"))
	if !ok {
		return
	}
	comparison, err := a.services.Comparison.Compare(r.Context(), pullrequest.CompareInput{
		Actor: req.principal, BaseRepositoryID: req.row.ID, HeadRepositoryID: headRepositoryID,
		BaseRef: baseRef, HeadRef: headBranch, ReadOnly: true,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	files := stripPatches(comparison.Files)
	writeAPIJSON(w, http.StatusOK, false, compareResponse{
		BaseRef: comparison.BaseRef, HeadRef: comparison.HeadRef,
		BaseOID: comparison.BaseOID, HeadOID: comparison.HeadOID,
		MergeBaseOID: comparison.MergeBaseOID,
		AheadBy:      comparison.Ahead, TotalCommits: comparison.CommitCount,
		ChangedFiles: comparison.ChangedFileCount,
		Additions:    comparison.Additions, Deletions: comparison.Deletions,
		Truncated: comparison.Truncated, Files: files,
	})
}

// stripPatches returns the file metadata without patch bodies. Every other
// field — including the truncation markers and the deferred-patch flag —
// is carried through unchanged, so a file list and a diff of the same pull
// request agree on everything except the patch text itself.
func stripPatches(files []platformgit.DiffFile) []platformgit.DiffFile {
	stripped := make([]platformgit.DiffFile, 0, len(files))
	for _, file := range files {
		file.Patch = ""
		stripped = append(stripped, file)
	}
	return stripped
}

// diffPage serves both the diff and the file list from the one diff
// service page, so the caps and truncation metadata cannot drift between
// them or from the web files view that reads the same service.
func (a *pullRequestAPI) diffPage(w http.ResponseWriter, r *http.Request, withPatches bool) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	page, err := parsePagination(r)
	if err != nil {
		writeValidationError(w, err)
		return
	}
	input := pullrequest.DiffPageInput{
		GetInput: pullrequest.GetInput{
			Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		},
		VersionID: r.URL.Query().Get("version_id"),
		Limit:     page.perPage,
	}
	if offset := page.offset(); offset > 0 {
		// A continuation is pinned to the revision it pages through. The
		// current revision comes from the pull request itself; a caller
		// paging a historical version names its object IDs explicitly.
		revision := pullrequest.DiffRevision{
			ID:      r.URL.Query().Get("version_id"),
			BaseOID: r.URL.Query().Get("base_oid"),
			HeadOID: r.URL.Query().Get("head_oid"),
		}
		if revision.BaseOID == "" || revision.HeadOID == "" {
			pr, err := a.services.Lifecycle.Get(r.Context(), input.GetInput)
			if err != nil {
				writeDomainError(w, err)
				return
			}
			revision.BaseOID, revision.HeadOID = pr.ResolvedBaseOID, pr.ResolvedHeadOID
			if revision.ID == "" {
				revision.ID = pr.DiffVersionID
			}
		}
		input.After = &pullrequest.DiffCursor{Offset: offset, Revision: revision}
	}
	found, err := a.services.Diff.Page(r.Context(), input)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if found.Files == nil {
		found.Files = []platformgit.DiffFile{}
	}
	if !withPatches {
		found.Files = stripPatches(found.Files)
	}
	if link := linkHeader(r, page, found.Next != nil); link != "" {
		w.Header().Set("Link", link)
	}
	writeAPIJSON(w, http.StatusOK, false, found)
}

func (a *pullRequestAPI) diff(w http.ResponseWriter, r *http.Request) {
	a.diffPage(w, r, true)
}

func (a *pullRequestAPI) files(w http.ResponseWriter, r *http.Request) {
	a.diffPage(w, r, false)
}

func (a *pullRequestAPI) file(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	found, err := a.services.Diff.File(r.Context(), pullrequest.DiffFileInput{
		GetInput: pullrequest.GetInput{
			Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		},
		VersionID: r.URL.Query().Get("version_id"),
		Path:      r.PathValue("path"),
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, false, found)
}

// pageSlice applies the offset pagination contract to a list the service
// returns whole (reviews, threads, check runs), reporting whether a next
// page exists for the Link header.
func pageSlice[T any](items []T, page pagination) ([]T, bool) {
	if page.offset() >= len(items) {
		return []T{}, false
	}
	rest := items[page.offset():]
	if len(rest) > page.perPage {
		return rest[:page.perPage], true
	}
	return rest, false
}

// reviewDismissalResponse is one approval dismissal.
type reviewDismissalResponse struct {
	Reason     string     `json:"reason"`
	At         string     `json:"at"`
	OldHeadOID string     `json:"old_head_oid"`
	NewHeadOID string     `json:"new_head_oid"`
	User       *issueUser `json:"user"`
}

// reviewResponse is one submitted review. The id is the opaque identifier
// the review was addressed by in the path family; there is no human name
// for a review, which is the case the naming contract reserves ids for.
type reviewResponse struct {
	ID        string                   `json:"id"`
	User      *issueUser               `json:"user"`
	State     string                   `json:"state"`
	Body      string                   `json:"body"`
	HeadOID   string                   `json:"head_oid"`
	CreatedAt string                   `json:"created_at"`
	UpdatedAt string                   `json:"updated_at"`
	Dismissal *reviewDismissalResponse `json:"dismissal"`
}

func (a *pullRequestAPI) newReviewResponse(ctx context.Context, req pullRequestRequest, review pullrequest.Review) reviewResponse {
	response := reviewResponse{
		ID: review.ID, User: req.users.user(ctx, review.ReviewerID),
		State: string(review.State), Body: review.Body, HeadOID: review.HeadOID,
		CreatedAt: formatIssueTime(review.CreatedAt),
		UpdatedAt: formatIssueTime(review.UpdatedAt),
	}
	if review.Dismissal != nil {
		response.Dismissal = &reviewDismissalResponse{
			Reason:     review.Dismissal.Reason,
			At:         formatIssueTime(review.Dismissal.At),
			OldHeadOID: review.Dismissal.OldHeadOID,
			NewHeadOID: review.Dismissal.NewHeadOID,
			User:       req.users.user(ctx, review.Dismissal.ActorID),
		}
	}
	return response
}

// reviewListResponse is the review history with its aggregate, so a client
// renders the decision state without re-deriving it from the history.
type reviewListResponse struct {
	AggregateState string           `json:"aggregate_state"`
	Reviews        []reviewResponse `json:"reviews"`
}

func (a *pullRequestAPI) listReviews(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	page, err := parsePagination(r)
	if err != nil {
		writeValidationError(w, err)
		return
	}
	summary, err := a.services.Lifecycle.ListReviews(r.Context(), pullrequest.GetInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	sliced, hasMore := pageSlice(summary.Reviews, page)
	items := make([]reviewResponse, 0, len(sliced))
	for _, review := range sliced {
		items = append(items, a.newReviewResponse(r.Context(), req, review))
	}
	if link := linkHeader(r, page, hasMore); link != "" {
		w.Header().Set("Link", link)
	}
	writeAPIJSON(w, http.StatusOK, false, reviewListResponse{
		AggregateState: string(summary.AggregateState), Reviews: items,
	})
}

func (a *pullRequestAPI) getReview(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	summary, err := a.services.Lifecycle.ListReviews(r.Context(), pullrequest.GetInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	for _, review := range summary.Reviews {
		if review.ID == r.PathValue("review_id") {
			writeAPIJSON(w, http.StatusOK, false, a.newReviewResponse(r.Context(), req, review))
			return
		}
	}
	writeAPINotFound(w)
}

// reviewCreateBody accepts the domain state spelling and GitHub's event
// spelling; naming both differently is a validation error.
type reviewCreateBody struct {
	State string `json:"state"`
	Event string `json:"event"`
	Body  string `json:"body"`
}

func (a *pullRequestAPI) createReview(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	if _, ok := a.authorizeWrite(w, r, &req); !ok {
		return
	}
	var body reviewCreateBody
	if !decodePullRequestJSON(w, r, &body) {
		return
	}
	state := pullrequest.ReviewState(body.State)
	switch strings.ToUpper(body.Event) {
	case "":
	case "COMMENT":
		state = mergeReviewState(w, state, pullrequest.ReviewStateComment)
	case "APPROVE":
		state = mergeReviewState(w, state, pullrequest.ReviewStateApproved)
	case "REQUEST_CHANGES":
		state = mergeReviewState(w, state, pullrequest.ReviewStateChangesRequested)
	default:
		writeError(w, http.StatusUnprocessableEntity, "event must be COMMENT, APPROVE, or REQUEST_CHANGES")
		return
	}
	if state == "" && body.Event != "" {
		return // mergeReviewState already answered.
	}
	created, err := a.services.Lifecycle.SubmitReview(r.Context(), pullrequest.SubmitReviewInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		State: state, Body: body.Body, Request: requestContextFor(r),
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusCreated, false, a.newReviewResponse(r.Context(), req, created))
}

func mergeReviewState(w http.ResponseWriter, named, fromEvent pullrequest.ReviewState) pullrequest.ReviewState {
	if named != "" && named != fromEvent {
		writeError(w, http.StatusUnprocessableEntity, "state and event name different review states")
		return ""
	}
	return fromEvent
}

// reviewCommentResponse is one comment in a review thread. A deleted
// comment keeps its place as a tombstone: deleted is read, not inferred
// from an empty body.
type reviewCommentResponse struct {
	ID        string     `json:"id"`
	ThreadID  string     `json:"thread_id"`
	User      *issueUser `json:"user"`
	Body      string     `json:"body"`
	CreatedAt string     `json:"created_at"`
	EditedAt  *string    `json:"edited_at"`
	Deleted   bool       `json:"deleted"`
	Version   int        `json:"version"`
	Outdated  bool       `json:"outdated"`
}

func (a *pullRequestAPI) newReviewCommentResponse(ctx context.Context, req pullRequestRequest, comment pullrequest.ReviewComment) reviewCommentResponse {
	return reviewCommentResponse{
		ID: comment.ID, ThreadID: comment.ThreadID,
		User: req.users.user(ctx, comment.AuthorID),
		Body: comment.Body, CreatedAt: formatIssueTime(comment.CreatedAt),
		EditedAt: formatOptionalTime(comment.EditedAt),
		Deleted:  comment.DeletedAt != nil,
		Version:  comment.Version, Outdated: comment.Outdated,
	}
}

// reviewThreadResponse is one anchored discussion.
type reviewThreadResponse struct {
	ID         string                  `json:"id"`
	Path       string                  `json:"path"`
	Side       string                  `json:"side"`
	StartLine  *int                    `json:"start_line"`
	Line       int                     `json:"line"`
	HeadOID    string                  `json:"head_oid"`
	Outdated   bool                    `json:"outdated"`
	Resolved   bool                    `json:"resolved"`
	ResolvedAt *string                 `json:"resolved_at"`
	ResolvedBy *issueUser              `json:"resolved_by"`
	CreatedAt  string                  `json:"created_at"`
	Comments   []reviewCommentResponse `json:"comments"`
}

func (a *pullRequestAPI) newReviewThreadResponse(ctx context.Context, req pullRequestRequest, thread pullrequest.ReviewThread) reviewThreadResponse {
	response := reviewThreadResponse{
		ID: thread.ID, Path: thread.Anchor.FilePath, Side: string(thread.Anchor.Side),
		Line: thread.Anchor.Line, HeadOID: thread.Anchor.HeadOID,
		Outdated: thread.Outdated, Resolved: thread.IsResolved(),
		ResolvedAt: formatOptionalTime(thread.ResolvedAt),
		ResolvedBy: req.users.user(ctx, thread.ResolvedBy),
		CreatedAt:  formatIssueTime(thread.CreatedAt),
		Comments:   make([]reviewCommentResponse, 0, len(thread.Comments)),
	}
	if thread.Anchor.StartLine != 0 {
		response.StartLine = &thread.Anchor.StartLine
	}
	for _, comment := range thread.Comments {
		response.Comments = append(response.Comments, a.newReviewCommentResponse(ctx, req, comment))
	}
	return response
}

func (a *pullRequestAPI) listThreads(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	page, err := parsePagination(r)
	if err != nil {
		writeValidationError(w, err)
		return
	}
	threads, err := a.services.Lifecycle.ListReviewThreads(r.Context(), pullrequest.ListReviewThreadsInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		UnresolvedOnly: r.URL.Query().Get("unresolved") == "true",
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	sliced, hasMore := pageSlice(threads, page)
	items := make([]reviewThreadResponse, 0, len(sliced))
	for _, thread := range sliced {
		items = append(items, a.newReviewThreadResponse(r.Context(), req, thread))
	}
	if link := linkHeader(r, page, hasMore); link != "" {
		w.Header().Set("Link", link)
	}
	writeAPIJSON(w, http.StatusOK, false, items)
}

// threadCreateBody anchors a new thread. head_oid may be omitted, in
// which case the thread anchors to the head the pull request currently
// records; naming a stale head is the service's conflict to report.
type threadCreateBody struct {
	Path          string `json:"path"`
	Side          string `json:"side"`
	StartLine     int    `json:"start_line"`
	Line          int    `json:"line"`
	HeadOID       string `json:"head_oid"`
	DiffVersionID string `json:"diff_version_id"`
	Body          string `json:"body"`
}

func (a *pullRequestAPI) createThread(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	if _, ok := a.authorizeWrite(w, r, &req); !ok {
		return
	}
	var body threadCreateBody
	if !decodePullRequestJSON(w, r, &body) {
		return
	}
	if body.HeadOID == "" {
		pr, err := a.services.Lifecycle.Get(r.Context(), pullrequest.GetInput{
			Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		body.HeadOID = pr.ResolvedHeadOID
	}
	created, err := a.services.Lifecycle.CreateReviewThread(r.Context(), pullrequest.CreateReviewThreadInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		Anchor: pullrequest.ReviewAnchor{
			FilePath: body.Path, Side: pullrequest.DiffSide(body.Side),
			StartLine: body.StartLine, Line: body.Line, HeadOID: body.HeadOID,
		},
		Body: body.Body, DiffVersionID: body.DiffVersionID,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusCreated, false, a.newReviewThreadResponse(r.Context(), req, created))
}

func (a *pullRequestAPI) replyToThread(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	if _, ok := a.authorizeWrite(w, r, &req); !ok {
		return
	}
	var body struct {
		Body string `json:"body"`
	}
	if !decodePullRequestJSON(w, r, &body) {
		return
	}
	created, err := a.services.Lifecycle.ReplyToReviewThread(r.Context(), pullrequest.ReplyToReviewThreadInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		ThreadID: r.PathValue("thread_id"), Body: body.Body,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusCreated, false, a.newReviewCommentResponse(r.Context(), req, created))
}

func (a *pullRequestAPI) editComment(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	if _, ok := a.authorizeWrite(w, r, &req); !ok {
		return
	}
	var body struct {
		Body    *string `json:"body"`
		Version *int    `json:"version"`
	}
	if !decodePullRequestJSON(w, r, &body) {
		return
	}
	if body.Body == nil || body.Version == nil {
		writeError(w, http.StatusUnprocessableEntity, "an edit must name the body and the version it read")
		return
	}
	updated, err := a.services.Lifecycle.EditReviewComment(r.Context(), pullrequest.EditReviewCommentInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		CommentID: r.PathValue("comment_id"), Body: *body.Body,
		ExpectedVersion: *body.Version,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, false, a.newReviewCommentResponse(r.Context(), req, updated))
}

func (a *pullRequestAPI) deleteComment(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	if _, ok := a.authorizeWrite(w, r, &req); !ok {
		return
	}
	if err := a.services.Lifecycle.DeleteReviewComment(r.Context(), pullrequest.DeleteReviewCommentInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		CommentID: r.PathValue("comment_id"), Request: requestContextFor(r),
	}); err != nil {
		writeDomainError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (a *pullRequestAPI) resolveThread(w http.ResponseWriter, r *http.Request) {
	a.setThreadResolution(w, r, true)
}

func (a *pullRequestAPI) unresolveThread(w http.ResponseWriter, r *http.Request) {
	a.setThreadResolution(w, r, false)
}

func (a *pullRequestAPI) setThreadResolution(w http.ResponseWriter, r *http.Request, resolved bool) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	if _, ok := a.authorizeWrite(w, r, &req); !ok {
		return
	}
	input := pullrequest.SetReviewThreadResolutionInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		ThreadID: r.PathValue("thread_id"), Request: requestContextFor(r),
	}
	var err error
	if resolved {
		err = a.services.Lifecycle.ResolveReviewThread(r.Context(), input)
	} else {
		err = a.services.Lifecycle.UnresolveReviewThread(r.Context(), input)
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	// Answer with the thread as it now stands, read back through the same
	// list a client would refresh from.
	threads, err := a.services.Lifecycle.ListReviewThreads(r.Context(), pullrequest.ListReviewThreadsInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
	})
	if err == nil {
		for _, thread := range threads {
			if thread.ID == input.ThreadID {
				writeAPIJSON(w, http.StatusOK, false, a.newReviewThreadResponse(r.Context(), req, thread))
				return
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// checkRunResponse is one check report at the current head. The name is
// the identity a client reads; the internal row id is not exposed.
type checkRunResponse struct {
	Name        string                        `json:"name"`
	HeadOID     string                        `json:"head_oid"`
	Status      string                        `json:"status"`
	Conclusion  *string                       `json:"conclusion"`
	DetailsURL  string                        `json:"details_url"`
	Required    bool                          `json:"required"`
	CreatedAt   string                        `json:"created_at"`
	UpdatedAt   string                        `json:"updated_at"`
	Summary     string                        `json:"summary,omitempty"`
	Annotations []pullrequest.CheckAnnotation `json:"annotations,omitempty"`
}

func (a *pullRequestAPI) listCheckRuns(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	page, err := parsePagination(r)
	if err != nil {
		writeValidationError(w, err)
		return
	}
	runs, err := a.services.Lifecycle.ListCheckRuns(r.Context(), pullrequest.GetInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	sliced, hasMore := pageSlice(runs, page)
	items := make([]checkRunResponse, 0, len(sliced))
	for _, run := range sliced {
		items = append(items, checkRunResponse{
			Name: run.Name, HeadOID: run.HeadOID, Status: string(run.Status),
			Conclusion: optionalString(string(run.Conclusion)),
			DetailsURL: run.DetailsURL, Required: run.Required,
			CreatedAt: formatIssueTime(run.CreatedAt),
			UpdatedAt: formatIssueTime(run.UpdatedAt),
			Summary:   run.Summary, Annotations: run.Annotations,
		})
	}
	if link := linkHeader(r, page, hasMore); link != "" {
		w.Header().Set("Link", link)
	}
	writeAPIJSON(w, http.StatusOK, false, items)
}

// mergeBody is the accepted merge request. head_oid is required: see the
// note at the top of this file.
type mergeBody struct {
	Method  string `json:"method"`
	HeadOID string `json:"head_oid"`
}

func (a *pullRequestAPI) merge(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	user, ok := a.authorizeWrite(w, r, &req)
	if !ok {
		return
	}
	var body mergeBody
	if !decodePullRequestJSON(w, r, &body) {
		return
	}
	if body.HeadOID == "" {
		writeError(w, http.StatusUnprocessableEntity,
			"a merge must name the head_oid it reviewed",
			FieldError{Resource: "PullRequest", Field: "head_oid", Code: "missing_field",
				Message: "head_oid is required"})
		return
	}
	identity := commitIdentityFor(user)
	merged, err := a.services.Merge.Merge(r.Context(), pullrequest.MergeInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		Method: pullrequest.MergeMethod(body.Method), ExpectedHeadOID: body.HeadOID,
		Author: identity, Committer: identity, Request: requestContextFor(r),
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, false, a.newPullRequestResponse(r.Context(), req, merged))
}

// commitIdentityFor is the recorded identity of the merging account, with
// the same fallback the merge-automation worker uses when an account
// record is incomplete.
func commitIdentityFor(user identityUser) platformgit.CommitIdentity {
	name := user.Username
	if name == "" {
		name = user.ID
	}
	email := user.Email
	if email == "" {
		email = name + "@users.noreply.invalid"
	}
	return platformgit.CommitIdentity{Name: name, Email: email}
}

// conflictGuidanceResponse carries the local resolution commands verbatim.
type conflictGuidanceResponse struct {
	BaseRef        string   `json:"base_ref"`
	HeadRef        string   `json:"head_ref"`
	SameRepository bool     `json:"same_repository"`
	Commands       []string `json:"commands"`
}

// reviewGateResponse is the review-requirement gate of a mergeability
// answer.
type reviewGateResponse struct {
	Satisfied          bool                `json:"satisfied"`
	ApprovalCount      int64               `json:"approval_count"`
	AuthorCredited     bool                `json:"author_credited"`
	MissingApprovals   int64               `json:"missing_approvals"`
	MissingReviewers   []*issueUser        `json:"missing_reviewers"`
	ChangesRequestedBy []*issueUser        `json:"changes_requested_by"`
	StaleApprovalsBy   []*issueUser        `json:"stale_approvals_by"`
	DismissedApprovals []dismissedApproval `json:"dismissed_approvals"`
}

type dismissedApproval struct {
	User       *issueUser `json:"user"`
	Reason     string     `json:"reason"`
	At         string     `json:"at"`
	OldHeadOID string     `json:"old_head_oid"`
	NewHeadOID string     `json:"new_head_oid"`
}

// blockedCheckResponse is one required check holding the merge.
type blockedCheckResponse struct {
	Name       string  `json:"name"`
	Reason     string  `json:"reason"`
	Conclusion *string `json:"conclusion"`
}

// mergeabilityResponse is the whole merge-gate answer for one pull
// request. conflict_state distinguishes a computation still pending
// (unknown) from a computed conflict; neither is mergeable.
type mergeabilityResponse struct {
	Number                    int64                     `json:"number"`
	State                     string                    `json:"state"`
	Draft                     bool                      `json:"draft"`
	BaseOID                   string                    `json:"base_oid"`
	HeadOID                   string                    `json:"head_oid"`
	Mergeable                 bool                      `json:"mergeable"`
	ConflictState             string                    `json:"conflict_state"`
	Conflicting               bool                      `json:"conflicting"`
	ConflictingPaths          []string                  `json:"conflicting_paths"`
	ConflictingPathsTruncated bool                      `json:"conflicting_paths_truncated"`
	ComputedAt                *string                   `json:"computed_at"`
	Guidance                  *conflictGuidanceResponse `json:"guidance"`
	Reviews                   reviewGateResponse        `json:"reviews"`
	BlockedChecks             []blockedCheckResponse    `json:"blocked_checks"`
	AllowedMergeMethods       allowedMergeMethods       `json:"allowed_merge_methods"`
}

type allowedMergeMethods struct {
	Merge  bool `json:"merge"`
	Squash bool `json:"squash"`
	Rebase bool `json:"rebase"`
}

func (a *pullRequestAPI) mergeability(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	found, err := a.services.Merge.Mergeability(r.Context(), pullrequest.GetInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	ctx := r.Context()
	evaluation := found.Evaluation
	response := mergeabilityResponse{
		Number: found.Number, State: string(found.State), Draft: found.Draft,
		BaseOID: found.BaseOID, HeadOID: found.HeadOID,
		Mergeable:                 found.Mergeable,
		ConflictState:             string(evaluation.ConflictState),
		Conflicting:               evaluation.Conflicting,
		ConflictingPaths:          evaluation.ConflictingPaths,
		ConflictingPathsTruncated: found.Conflicts.ConflictingPathsTruncated,
		Reviews: reviewGateResponse{
			Satisfied:          evaluation.Reviews.Satisfied,
			ApprovalCount:      evaluation.Reviews.ApprovalCount,
			AuthorCredited:     evaluation.Reviews.AuthorCredited,
			MissingApprovals:   evaluation.Reviews.MissingApprovals,
			MissingReviewers:   []*issueUser{},
			ChangesRequestedBy: usersFor(ctx, req, evaluation.Reviews.ChangesRequestedBy),
			StaleApprovalsBy:   usersFor(ctx, req, evaluation.Reviews.StaleApprovalsBy),
			DismissedApprovals: []dismissedApproval{},
		},
		BlockedChecks: []blockedCheckResponse{},
		AllowedMergeMethods: allowedMergeMethods{
			Merge: found.AllowedMethods.MergeCommit, Squash: found.AllowedMethods.Squash,
			Rebase: found.AllowedMethods.Rebase,
		},
	}
	if response.ConflictingPaths == nil {
		response.ConflictingPaths = []string{}
	}
	if !found.Conflicts.ComputedAt.IsZero() {
		computed := formatIssueTime(found.Conflicts.ComputedAt)
		response.ComputedAt = &computed
	}
	if evaluation.Conflicting {
		guidance := found.Conflicts.Guidance
		response.Guidance = &conflictGuidanceResponse{
			BaseRef: guidance.BaseRef, HeadRef: guidance.HeadRef,
			SameRepository: guidance.SameRepository, Commands: guidance.Commands,
		}
	}
	for _, reviewer := range evaluation.Reviews.MissingReviewers {
		response.Reviews.MissingReviewers = append(response.Reviews.MissingReviewers,
			&issueUser{Login: reviewer.Username})
	}
	dismissedIDs := make([]string, 0, len(evaluation.Reviews.DismissedApprovalsBy))
	for id := range evaluation.Reviews.DismissedApprovalsBy {
		dismissedIDs = append(dismissedIDs, id)
	}
	sort.Strings(dismissedIDs)
	for _, id := range dismissedIDs {
		dismissal := evaluation.Reviews.DismissedApprovalsBy[id]
		response.Reviews.DismissedApprovals = append(response.Reviews.DismissedApprovals, dismissedApproval{
			User: req.users.user(ctx, id), Reason: dismissal.Reason,
			At: formatIssueTime(dismissal.At), OldHeadOID: dismissal.OldHeadOID,
			NewHeadOID: dismissal.NewHeadOID,
		})
	}
	for _, blocked := range evaluation.BlockedChecks {
		response.BlockedChecks = append(response.BlockedChecks, blockedCheckResponse{
			Name: blocked.Name, Reason: string(blocked.Reason),
			Conclusion: optionalString(string(blocked.Conclusion)),
		})
	}
	writeAPIJSON(w, http.StatusOK, false, response)
}

func usersFor(ctx context.Context, req pullRequestRequest, ids []string) []*issueUser {
	users := make([]*issueUser, 0, len(ids))
	for _, id := range ids {
		users = append(users, req.users.user(ctx, id))
	}
	return users
}

// autoMergeResponse is the auto-merge state of one pull request. merged
// reports that the pull request has already merged — enabling auto-merge
// on a ready pull request merges it in the same request, and the state
// answer says so rather than claiming a pending intent.
type autoMergeResponse struct {
	Enabled     bool       `json:"enabled"`
	Method      *string    `json:"method"`
	RequestedBy *issueUser `json:"requested_by"`
	Merged      bool       `json:"merged"`
}

// queueResponse is the merge-queue state of one pull request.
type queueResponse struct {
	Queued      bool       `json:"queued"`
	EntryID     *string    `json:"entry_id"`
	Position    int        `json:"position"`
	Method      *string    `json:"method"`
	BaseRef     *string    `json:"base_ref"`
	BaseOID     *string    `json:"base_oid"`
	RequestedBy *issueUser `json:"requested_by"`
}

func requestedByUser(login string) *issueUser {
	if login == "" {
		return nil
	}
	return &issueUser{Login: login}
}

func (a *pullRequestAPI) automationState(ctx context.Context, req pullRequestRequest, number int64) (pullrequest.MergeAutomationState, pullrequest.PullRequest, error) {
	input := pullrequest.GetInput{Actor: req.principal, RepositoryID: req.row.ID, Number: number}
	state, err := a.services.Merge.AutomationState(ctx, input)
	if err != nil {
		return pullrequest.MergeAutomationState{}, pullrequest.PullRequest{}, err
	}
	pr, err := a.services.Lifecycle.Get(ctx, input)
	if err != nil {
		return pullrequest.MergeAutomationState{}, pullrequest.PullRequest{}, err
	}
	return state, pr, nil
}

func (a *pullRequestAPI) writeAutoMergeState(w http.ResponseWriter, r *http.Request, req pullRequestRequest, number int64) {
	state, pr, err := a.automationState(r.Context(), req, number)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, false, autoMergeResponse{
		Enabled:     state.AutoMerge.Enabled,
		Method:      optionalString(string(state.AutoMerge.Method)),
		RequestedBy: requestedByUser(state.AutoMerge.RequestedBy),
		Merged:      pr.State == pullrequest.StateMerged,
	})
}

func (a *pullRequestAPI) autoMergeState(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	a.writeAutoMergeState(w, r, req, number)
}

// scheduleBody is the accepted auto-merge / merge-queue request. The head
// pin is optional here; see the note at the top of this file.
type scheduleBody struct {
	Method  string `json:"method"`
	HeadOID string `json:"head_oid"`
}

func (a *pullRequestAPI) enableAutoMerge(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	if _, ok := a.authorizeWrite(w, r, &req); !ok {
		return
	}
	var body scheduleBody
	if !decodeOptionalPullRequestJSON(w, r, &body) {
		return
	}
	if err := a.services.Merge.EnableAutoMerge(r.Context(), pullrequest.ScheduleMergeInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		Method: pullrequest.MergeMethod(body.Method), ExpectedHeadOID: body.HeadOID,
		Request: requestContextFor(r),
	}); err != nil {
		writeDomainError(w, err)
		return
	}
	a.writeAutoMergeState(w, r, req, number)
}

func (a *pullRequestAPI) disableAutoMerge(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	if _, ok := a.authorizeWrite(w, r, &req); !ok {
		return
	}
	if err := a.services.Merge.DisableAutoMerge(r.Context(), pullrequest.DisableAutoMergeInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		Request: requestContextFor(r),
	}); err != nil {
		writeDomainError(w, err)
		return
	}
	a.writeAutoMergeState(w, r, req, number)
}

func (a *pullRequestAPI) writeQueueState(w http.ResponseWriter, r *http.Request, req pullRequestRequest, number int64, status int) {
	state, _, err := a.automationState(r.Context(), req, number)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeAPIJSON(w, status, false, queueResponse{
		Queued:      state.Queue.Queued,
		EntryID:     optionalString(state.Queue.EntryID),
		Position:    state.Queue.Position,
		Method:      optionalString(string(state.Queue.Method)),
		BaseRef:     optionalString(state.Queue.BaseRef),
		BaseOID:     optionalString(state.Queue.BaseOID),
		RequestedBy: requestedByUser(state.Queue.RequestedBy),
	})
}

func (a *pullRequestAPI) queueState(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	a.writeQueueState(w, r, req, number, http.StatusOK)
}

func (a *pullRequestAPI) enqueue(w http.ResponseWriter, r *http.Request) {
	req, number, ok := a.resolveNumber(w, r)
	if !ok {
		return
	}
	if _, ok := a.authorizeWrite(w, r, &req); !ok {
		return
	}
	var body scheduleBody
	if !decodeOptionalPullRequestJSON(w, r, &body) {
		return
	}
	if _, err := a.services.Merge.EnqueueMerge(r.Context(), pullrequest.ScheduleMergeInput{
		Actor: req.principal, RepositoryID: req.row.ID, Number: number,
		Method: pullrequest.MergeMethod(body.Method), ExpectedHeadOID: body.HeadOID,
		Request: requestContextFor(r),
	}); err != nil {
		writeDomainError(w, err)
		return
	}
	a.writeQueueState(w, r, req, number, http.StatusCreated)
}
