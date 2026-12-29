package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/identity"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/go-gitnest/GitNest/internal/transport/http/api"
)

// The pull-request API's contract (W3.19).
//
// Like the issue tests, these assert the HTTP surface — status codes,
// response shapes, headers, and which refusals are distinguishable —
// against a fake service. The rules behind them are asserted in
// internal/pullrequest. The shape assertions name every field and its
// JSON type, so removing a field or changing its type fails here, which
// is the acceptance rule for the versioned surface.

const (
	prBaseOID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	prHeadOID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	prBase    = "/api/v1/repos/alice/private-repo/pulls"
	prPath    = prBase + "/7"
)

// fakePullRequests implements every pull-request service interface the
// transport consumes, recording what it was asked.
type fakePullRequests struct {
	pr      pullrequest.PullRequest
	second  pullrequest.PullRequest
	calls   int
	reviews []pullrequest.Review
	threads []pullrequest.ReviewThread
	checks  []pullrequest.CheckRun

	diffPage      pullrequest.DiffPage
	mergeability  pullrequest.Mergeability
	automation    pullrequest.MergeAutomationState
	mergeOnEnable bool

	createErr, editErr, mergeErr, reviewErr, listErr error

	created   *pullrequest.CreateInput
	edited    *pullrequest.EditInput
	compared  *pullrequest.CompareInput
	diffInput *pullrequest.DiffPageInput
	merged    *pullrequest.MergeInput
	scheduled *pullrequest.ScheduleMergeInput
	listed    *pullrequest.ListInput
}

func (f *fakePullRequests) Create(_ context.Context, input pullrequest.CreateInput) (pullrequest.PullRequest, error) {
	f.calls++
	f.created = &input
	if f.createErr != nil {
		return pullrequest.PullRequest{}, f.createErr
	}
	created := f.pr
	created.Title, created.Body, created.Draft = input.Title, input.Body, input.Draft
	return created, nil
}

func (f *fakePullRequests) Get(_ context.Context, input pullrequest.GetInput) (pullrequest.PullRequest, error) {
	f.calls++
	if input.Number != f.pr.Number {
		return pullrequest.PullRequest{}, pullrequest.ErrNotFound
	}
	return f.pr, nil
}

func (f *fakePullRequests) List(_ context.Context, input pullrequest.ListInput) (pullrequest.Page, error) {
	f.calls++
	f.listed = &input
	if f.listErr != nil {
		return pullrequest.Page{}, f.listErr
	}
	if input.Before != nil {
		return pullrequest.Page{PullRequests: []pullrequest.PullRequest{}}, nil
	}
	cursor := pullrequest.SortKeyOf(f.second)
	return pullrequest.Page{
		PullRequests: []pullrequest.PullRequest{f.pr, f.second},
		HasMore:      true, Next: &cursor,
	}, nil
}

func (f *fakePullRequests) Edit(_ context.Context, input pullrequest.EditInput) (pullrequest.PullRequest, error) {
	f.calls++
	f.edited = &input
	if f.editErr != nil {
		return pullrequest.PullRequest{}, f.editErr
	}
	if input.Title != nil {
		f.pr.Title = *input.Title
	}
	if input.Body != nil {
		f.pr.Body = *input.Body
	}
	if input.BaseRef != nil {
		f.pr.BaseRef = *input.BaseRef
	}
	f.pr.Version++
	return f.pr, nil
}

func (f *fakePullRequests) Close(_ context.Context, _ pullrequest.CloseInput) (pullrequest.PullRequest, error) {
	f.calls++
	at := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	f.pr.State, f.pr.ClosedAt, f.pr.ClosedBy = pullrequest.StateClosed, &at, issueOwnerID
	f.pr.Version++
	return f.pr, nil
}

func (f *fakePullRequests) Reopen(_ context.Context, _ pullrequest.ReopenInput) (pullrequest.PullRequest, error) {
	f.calls++
	f.pr.State, f.pr.ClosedAt, f.pr.ClosedBy = pullrequest.StateOpen, nil, ""
	f.pr.Version++
	return f.pr, nil
}

func (f *fakePullRequests) ReadyForReview(_ context.Context, _ pullrequest.SetDraftInput) (pullrequest.PullRequest, error) {
	f.calls++
	f.pr.Draft = false
	f.pr.Version++
	return f.pr, nil
}

func (f *fakePullRequests) ConvertToDraft(_ context.Context, _ pullrequest.SetDraftInput) (pullrequest.PullRequest, error) {
	f.calls++
	f.pr.Draft = true
	f.pr.Version++
	return f.pr, nil
}

func (f *fakePullRequests) SubmitReview(_ context.Context, input pullrequest.SubmitReviewInput) (pullrequest.Review, error) {
	f.calls++
	if f.reviewErr != nil {
		return pullrequest.Review{}, f.reviewErr
	}
	review := pullrequest.Review{
		ID: "01920000-0000-7000-8000-0000000000b1", ReviewerID: input.Actor.UserID,
		State: input.State, Body: input.Body, HeadOID: prHeadOID,
		CreatedAt: f.pr.CreatedAt, UpdatedAt: f.pr.UpdatedAt,
	}
	f.reviews = append([]pullrequest.Review{review}, f.reviews...)
	return review, nil
}

func (f *fakePullRequests) ListReviews(_ context.Context, _ pullrequest.GetInput) (pullrequest.ReviewSummary, error) {
	f.calls++
	return pullrequest.ReviewSummary{
		Reviews: f.reviews, AggregateState: pullrequest.ReviewAggregateApproved,
	}, nil
}

func (f *fakePullRequests) CreateReviewThread(_ context.Context, input pullrequest.CreateReviewThreadInput) (pullrequest.ReviewThread, error) {
	f.calls++
	thread := pullrequest.ReviewThread{
		ID: "01920000-0000-7000-8000-0000000000b2", Anchor: input.Anchor,
		CreatedAt: f.pr.CreatedAt,
		Comments: []pullrequest.ReviewComment{{
			ID: "01920000-0000-7000-8000-0000000000b3", AuthorID: input.Actor.UserID,
			Body: input.Body, CreatedAt: f.pr.CreatedAt, Version: 1,
		}},
	}
	thread.Comments[0].ThreadID = thread.ID
	f.threads = append(f.threads, thread)
	return thread, nil
}

func (f *fakePullRequests) ListReviewThreads(_ context.Context, input pullrequest.ListReviewThreadsInput) ([]pullrequest.ReviewThread, error) {
	f.calls++
	if !input.UnresolvedOnly {
		return f.threads, nil
	}
	var unresolved []pullrequest.ReviewThread
	for _, thread := range f.threads {
		if !thread.IsResolved() {
			unresolved = append(unresolved, thread)
		}
	}
	return unresolved, nil
}

func (f *fakePullRequests) ReplyToReviewThread(_ context.Context, input pullrequest.ReplyToReviewThreadInput) (pullrequest.ReviewComment, error) {
	f.calls++
	return pullrequest.ReviewComment{
		ID: "01920000-0000-7000-8000-0000000000b4", ThreadID: input.ThreadID,
		AuthorID: input.Actor.UserID, Body: input.Body,
		CreatedAt: f.pr.CreatedAt, Version: 1,
	}, nil
}

func (f *fakePullRequests) EditReviewComment(_ context.Context, input pullrequest.EditReviewCommentInput) (pullrequest.ReviewComment, error) {
	f.calls++
	at := f.pr.UpdatedAt
	return pullrequest.ReviewComment{
		ID: input.CommentID, ThreadID: f.threads[0].ID, AuthorID: input.Actor.UserID,
		Body: input.Body, CreatedAt: f.pr.CreatedAt, EditedAt: &at,
		Version: input.ExpectedVersion + 1,
	}, nil
}

func (f *fakePullRequests) DeleteReviewComment(_ context.Context, _ pullrequest.DeleteReviewCommentInput) error {
	f.calls++
	return nil
}

func (f *fakePullRequests) ResolveReviewThread(_ context.Context, input pullrequest.SetReviewThreadResolutionInput) error {
	f.calls++
	at := f.pr.UpdatedAt
	for i := range f.threads {
		if f.threads[i].ID == input.ThreadID {
			f.threads[i].ResolvedAt, f.threads[i].ResolvedBy = &at, input.Actor.UserID
		}
	}
	return nil
}

func (f *fakePullRequests) UnresolveReviewThread(_ context.Context, input pullrequest.SetReviewThreadResolutionInput) error {
	f.calls++
	for i := range f.threads {
		if f.threads[i].ID == input.ThreadID {
			f.threads[i].ResolvedAt, f.threads[i].ResolvedBy = nil, ""
		}
	}
	return nil
}

func (f *fakePullRequests) SubmitCheckRun(_ context.Context, _ pullrequest.SubmitCheckRunInput) (pullrequest.CheckRun, error) {
	f.calls++
	return pullrequest.CheckRun{}, nil
}

func (f *fakePullRequests) ListCheckRuns(_ context.Context, _ pullrequest.GetInput) ([]pullrequest.CheckRun, error) {
	f.calls++
	return f.checks, nil
}

func (f *fakePullRequests) Compare(_ context.Context, input pullrequest.CompareInput) (pullrequest.Comparison, error) {
	f.calls++
	f.compared = &input
	return pullrequest.Comparison{
		BaseRepositoryID: input.BaseRepositoryID, HeadRepositoryID: input.HeadRepositoryID,
		BaseRef: input.BaseRef, HeadRef: input.HeadRef,
		BaseOID: prBaseOID, HeadOID: prHeadOID, MergeBaseOID: prBaseOID,
		CommitCount: 3, Ahead: 3, ChangedFileCount: 2, Additions: 10, Deletions: 2,
		Files: f.diffPage.Files, Truncated: f.diffPage.Truncated,
	}, nil
}

func (f *fakePullRequests) Page(_ context.Context, input pullrequest.DiffPageInput) (pullrequest.DiffPage, error) {
	f.calls++
	f.diffInput = &input
	return f.diffPage, nil
}

func (f *fakePullRequests) File(_ context.Context, input pullrequest.DiffFileInput) (platformgit.DiffFile, error) {
	f.calls++
	for _, file := range f.diffPage.Files {
		if file.Path == input.Path {
			return file, nil
		}
	}
	return platformgit.DiffFile{}, pullrequest.ErrNotFound
}

func (f *fakePullRequests) Merge(_ context.Context, input pullrequest.MergeInput) (pullrequest.PullRequest, error) {
	f.calls++
	f.merged = &input
	if f.mergeErr != nil {
		return pullrequest.PullRequest{}, f.mergeErr
	}
	at := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	f.pr.State = pullrequest.StateMerged
	f.pr.MergeMethod = pullrequest.MergeMethodCommit
	if input.Method != "" {
		f.pr.MergeMethod = input.Method
	}
	f.pr.MergeCommitOID = "cccccccccccccccccccccccccccccccccccccccc"
	f.pr.MergedAt, f.pr.MergedBy = &at, input.Actor.UserID
	f.pr.Version++
	return f.pr, nil
}

func (f *fakePullRequests) EnableAutoMerge(_ context.Context, input pullrequest.ScheduleMergeInput) error {
	f.calls++
	f.scheduled = &input
	if f.mergeOnEnable {
		at := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
		f.pr.State, f.pr.MergedAt, f.pr.MergedBy = pullrequest.StateMerged, &at, input.Actor.UserID
		f.automation.AutoMerge = pullrequest.AutoMergeState{}
		return nil
	}
	f.automation.AutoMerge = pullrequest.AutoMergeState{
		Enabled: true, Method: pullrequest.MergeMethodSquash, RequestedBy: "alice",
	}
	return nil
}

func (f *fakePullRequests) DisableAutoMerge(_ context.Context, _ pullrequest.DisableAutoMergeInput) error {
	f.calls++
	f.automation.AutoMerge = pullrequest.AutoMergeState{}
	return nil
}

func (f *fakePullRequests) EnqueueMerge(_ context.Context, input pullrequest.ScheduleMergeInput) (string, error) {
	f.calls++
	f.scheduled = &input
	f.automation.Queue = pullrequest.MergeQueueState{
		Queued: true, EntryID: "01920000-0000-7000-8000-0000000000b5", Position: 2,
		Method: pullrequest.MergeMethodCommit, BaseRef: "main", BaseOID: prBaseOID,
		RequestedBy: "alice",
	}
	return f.automation.Queue.EntryID, nil
}

func (f *fakePullRequests) Mergeability(_ context.Context, _ pullrequest.GetInput) (pullrequest.Mergeability, error) {
	f.calls++
	return f.mergeability, nil
}

func (f *fakePullRequests) AutomationState(_ context.Context, _ pullrequest.GetInput) (pullrequest.MergeAutomationState, error) {
	f.calls++
	return f.automation, nil
}

// pullRequestHarness mounts the pull-request routes over a private
// repository alice owns. Anonymous callers resolve to no access, as the
// real repository service answers for a private repository; a test can
// grant the anonymous principal read to exercise the public shape.
type pullRequestHarness struct {
	t            *testing.T
	mux          *http.ServeMux
	service      *fakePullRequests
	repositories *fakeRepositories
	row          repository.Repository
}

func newPullRequestHarness(t *testing.T) *pullRequestHarness {
	t.Helper()
	row := repository.Repository{
		ID: "01920000-0000-7000-8000-0000000000a3", OwnerID: issueOwnerID,
		Name: "private-repo", Visibility: repository.VisibilityPrivate,
		DefaultBranch: "main", StorageID: "01920000-0000-7000-8000-0000000000a4",
	}
	repositories := newFakeRepositories()
	repositories.add(row, repository.LevelAdmin)
	repositories.withViewerLevel(row.ID, "", repository.LevelNone)
	repositories.withViewerLevel(row.ID, issueOtherID, repository.LevelRead)

	alice := identity.User{ID: issueOwnerID, Username: "alice", Email: "alice@example.com", Status: identity.StatusActive}
	bob := identity.User{ID: issueOtherID, Username: "bob", Email: "bob@example.com", Status: identity.StatusActive}
	owners := &fakeOwners{
		users: map[string]identity.User{"alice": alice, "bob": bob},
		byID:  map[string]identity.User{issueOwnerID: alice, issueOtherID: bob},
	}
	accounts := &fakeAccounts{resolve: func(_ context.Context, token string) (identity.User, identity.Session, []byte, error) {
		switch token {
		case "alice-token":
			return alice, identity.Session{ID: "session"}, identity.HashToken(csrfTokenValue), nil
		case "bob-token":
			return bob, identity.Session{ID: "session"}, identity.HashToken(csrfTokenValue), nil
		}
		return identity.User{}, identity.Session{}, nil, identity.ErrInvalidToken
	}}

	created := time.Date(2026, 10, 14, 10, 0, 0, 0, time.UTC)
	totalFiles := 5
	nextOffset := 2
	service := &fakePullRequests{
		pr: pullrequest.PullRequest{
			ID: "01920000-0000-7000-8000-0000000000a5", RepositoryID: row.ID, Number: 7,
			AuthorID: issueOwnerID, Title: "Add the thing", Body: "because",
			BaseRepositoryID: row.ID, BaseRef: "main",
			HeadRepositoryID: row.ID, HeadRef: "feature",
			ResolvedBaseOID: prBaseOID, ResolvedHeadOID: prHeadOID, MergeBaseOID: prBaseOID,
			State: pullrequest.StateOpen, CreatedAt: created, UpdatedAt: created, Version: 3,
			DiffVersionID: "01920000-0000-7000-8000-0000000000a6",
		},
		second: pullrequest.PullRequest{
			ID: "01920000-0000-7000-8000-0000000000a7", RepositoryID: row.ID, Number: 6,
			AuthorID: issueOtherID, Title: "Earlier", BaseRef: "main", HeadRef: "old",
			HeadRepositoryID: row.ID, ResolvedBaseOID: prBaseOID, ResolvedHeadOID: prHeadOID,
			State: pullrequest.StateOpen, CreatedAt: created.Add(-time.Hour),
			UpdatedAt: created.Add(-time.Hour), Version: 1,
		},
		reviews: []pullrequest.Review{{
			ID: "01920000-0000-7000-8000-0000000000b0", ReviewerID: issueOtherID,
			State: pullrequest.ReviewStateApproved, Body: "lgtm", HeadOID: prHeadOID,
			CreatedAt: created, UpdatedAt: created,
		}},
		threads: []pullrequest.ReviewThread{{
			ID: "01920000-0000-7000-8000-0000000000b2",
			Anchor: pullrequest.ReviewAnchor{
				FilePath: "main.go", Side: pullrequest.DiffSideRight, Line: 4, HeadOID: prHeadOID,
			},
			CreatedAt: created,
			Comments: []pullrequest.ReviewComment{{
				ID:       "01920000-0000-7000-8000-0000000000b3",
				ThreadID: "01920000-0000-7000-8000-0000000000b2",
				AuthorID: issueOtherID, Body: "why?", CreatedAt: created, Version: 1,
			}},
		}},
		checks: []pullrequest.CheckRun{{
			Name: "build", HeadOID: prHeadOID, Status: pullrequest.CheckStatusCompleted,
			Conclusion: pullrequest.CheckConclusionSuccess,
			DetailsURL: "https://example.com/build", Required: true,
			CreatedAt: created, UpdatedAt: created,
		}},
		diffPage: pullrequest.DiffPage{
			Files: []platformgit.DiffFile{
				{Path: "main.go", Status: "modified", ChangeType: "modified",
					Additions: 3, Deletions: 1, Patch: "@@ -1 +1 @@\n-old\n+new\n", PatchBytes: 20},
				{Path: "big.bin", Status: "added", ChangeType: "added", Binary: true,
					PatchBytes: 900000, PatchDeferred: true, Truncated: true,
					TruncationReason: "patch_deferred"},
			},
			TotalFiles: &totalFiles, ReturnedFiles: 2, Truncated: true,
			TruncationReason: "file_cap", PatchBytes: 900020,
			Revision: pullrequest.DiffRevision{
				ID:      "01920000-0000-7000-8000-0000000000a6",
				BaseOID: prBaseOID, HeadOID: prHeadOID, PatchFingerprint: "fp",
			},
			Next: &pullrequest.DiffCursor{Offset: nextOffset, Revision: pullrequest.DiffRevision{
				BaseOID: prBaseOID, HeadOID: prHeadOID,
			}},
		},
		mergeability: pullrequest.Mergeability{
			Number: 7, State: pullrequest.StateOpen,
			BaseOID: prBaseOID, HeadOID: prHeadOID, Mergeable: false,
			Evaluation: pullrequest.MergeabilityEvaluation{
				HeadOID: prHeadOID, Mergeable: false,
				Reviews: pullrequest.ReviewRequirementEvaluation{
					HeadOID: prHeadOID, Satisfied: false, ApprovalCount: 1,
					MissingApprovals: 1,
					MissingReviewers: []pullrequest.RequiredReviewer{
						{UserID: issueOtherID, Username: "bob"},
					},
				},
				BlockedChecks: []pullrequest.BlockedCheck{
					{Name: "build", Reason: pullrequest.CheckPending},
				},
				ConflictState: pullrequest.ConflictUnknown,
			},
			Conflicts:      pullrequest.ConflictStatus{State: pullrequest.ConflictUnknown, BaseOID: prBaseOID, HeadOID: prHeadOID},
			AllowedMethods: pullrequest.AllowedMergeMethods{MergeCommit: true, Squash: true},
		},
	}

	mux := http.NewServeMux()
	api.RegisterPullRequests(mux, accounts, owners, repositories, api.PullRequestServices{
		Lifecycle: service, Comparison: service, Diff: service, Merge: service,
	})
	api.RegisterCheckRuns(mux, accounts, owners, repositories, service)
	return &pullRequestHarness{t: t, mux: mux, service: service, repositories: repositories, row: row}
}

// do dispatches one request. auth is "", "alice", or "bob"; a signed-in
// request carries the session's CSRF token unless the test removes it
// through doRaw.
func (h *pullRequestHarness) do(method, path, body, auth string) *httptest.ResponseRecorder {
	h.t.Helper()
	headers := map[string]string{}
	if auth != "" {
		headers["Authorization"] = "Bearer " + auth + "-token"
		headers[api.CSRFTokenHeader] = csrfTokenValue
	}
	return h.doRaw(method, path, body, headers)
}

func (h *pullRequestHarness) doRaw(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	h.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	h.mux.ServeHTTP(recorder, request)
	return recorder
}

func (h *pullRequestHarness) wantStatus(recorder *httptest.ResponseRecorder, want int) {
	h.t.Helper()
	if recorder.Code != want {
		h.t.Fatalf("status = %d, want %d: %s", recorder.Code, want, recorder.Body.String())
	}
}

// assertShape fails when a field is missing, unexpected, or of another
// JSON type than the contract names. Kinds: string, number, bool, object,
// array, the nullable spellings string|null, object|null, number|null,
// and a trailing ? for an omitempty field that may be absent.
func assertShape(t *testing.T, body map[string]any, shape map[string]string) {
	t.Helper()
	for field, kind := range shape {
		value, present := body[field]
		if !present {
			if !strings.HasSuffix(kind, "?") {
				t.Errorf("field %q is missing from %v", field, body)
			}
			continue
		}
		kind = strings.TrimSuffix(kind, "?")
		if !kindMatches(value, kind) {
			t.Errorf("field %q = %#v, want JSON %s", field, value, kind)
		}
	}
	for field := range body {
		if _, named := shape[field]; !named {
			t.Errorf("field %q is not in the contract shape: %v", field, body)
		}
	}
}

func kindMatches(value any, kind string) bool {
	if strings.HasSuffix(kind, "|null") {
		return value == nil || kindMatches(value, strings.TrimSuffix(kind, "|null"))
	}
	switch kind {
	case "string":
		_, ok := value.(string)
		return ok
	case "number":
		_, ok := value.(float64)
		return ok
	case "bool":
		_, ok := value.(bool)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	}
	return false
}

func decodeObject(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", recorder.Body.String(), err)
	}
	return body
}

func decodeArray(t *testing.T, recorder *httptest.ResponseRecorder) []any {
	t.Helper()
	var body []any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", recorder.Body.String(), err)
	}
	return body
}

var pullRequestShape = map[string]string{
	"number": "number", "title": "string", "body": "string",
	"state": "string", "draft": "bool", "user": "object|null",
	"base": "object", "head": "object", "merge_base_oid": "string",
	"merged": "bool", "merge_method": "string|null",
	"merge_commit_oid": "string|null", "merged_at": "string|null",
	"merged_by": "object|null", "closed_at": "string|null",
	"closed_by": "object|null", "created_at": "string",
	"updated_at": "string", "version": "number",
}

var pullRequestRefShape = map[string]string{
	"ref": "string", "oid": "string", "label": "string",
	"repository": "object|null",
}

func assertPullRequestShape(t *testing.T, body map[string]any) {
	t.Helper()
	assertShape(t, body, pullRequestShape)
	assertShape(t, body["base"].(map[string]any), pullRequestRefShape)
	assertShape(t, body["head"].(map[string]any), pullRequestRefShape)
	if user, ok := body["user"].(map[string]any); ok {
		assertShape(t, user, map[string]string{"login": "string"})
	}
}

// TestPullRequestAnonymousPrivateIsNotFound is the acceptance rule: every
// endpoint answers an anonymous caller on a private repository with the
// same not-found, and no service is reached.
func TestPullRequestAnonymousPrivateIsNotFound(t *testing.T) {
	h := newPullRequestHarness(t)
	thread := "01920000-0000-7000-8000-0000000000b2"
	comment := "01920000-0000-7000-8000-0000000000b3"
	review := "01920000-0000-7000-8000-0000000000b0"
	for _, endpoint := range []struct{ method, path, body string }{
		{"GET", prBase, ""},
		{"POST", prBase, `{"title":"x","base_ref":"main","head_ref":"feature"}`},
		{"GET", prPath, ""},
		{"PATCH", prPath, `{"title":"x","version":3}`},
		{"GET", "/api/v1/repos/alice/private-repo/compare/main...feature", ""},
		{"GET", "/api/v1/repos/alice/private-repo/compare?base_ref=main&head_ref=feature", ""},
		{"GET", prPath + "/diff", ""},
		{"GET", prPath + "/files", ""},
		{"GET", prPath + "/files/main.go", ""},
		{"GET", prPath + "/reviews", ""},
		{"POST", prPath + "/reviews", `{"state":"approved"}`},
		{"GET", prPath + "/reviews/" + review, ""},
		{"GET", prPath + "/comments", ""},
		{"POST", prPath + "/comments", `{"path":"main.go","side":"right","line":4,"body":"why?"}`},
		{"POST", prPath + "/comments/" + thread + "/replies", `{"body":"because"}`},
		{"PATCH", prPath + "/comments/" + comment, `{"body":"edited","version":1}`},
		{"DELETE", prPath + "/comments/" + comment, ""},
		{"POST", prPath + "/threads/" + thread + "/resolve", ""},
		{"POST", prPath + "/threads/" + thread + "/unresolve", ""},
		{"GET", prPath + "/check-runs", ""},
		{"POST", prPath + "/check-runs", `{"name":"build","head_oid":"` + prHeadOID + `","status":"completed","conclusion":"success"}`},
		{"PUT", prPath + "/merge", `{"head_oid":"` + prHeadOID + `"}`},
		{"POST", prPath + "/merge", `{"head_oid":"` + prHeadOID + `"}`},
		{"GET", prPath + "/mergeability", ""},
		{"GET", prPath + "/auto-merge", ""},
		{"PUT", prPath + "/auto-merge", `{}`},
		{"POST", prPath + "/auto-merge", `{}`},
		{"DELETE", prPath + "/auto-merge", ""},
		{"GET", prPath + "/merge-queue", ""},
		{"POST", prPath + "/merge-queue", `{}`},
	} {
		recorder := h.do(endpoint.method, endpoint.path, endpoint.body, "")
		if recorder.Code != http.StatusNotFound {
			t.Errorf("%s %s: status = %d, want 404: %s",
				endpoint.method, endpoint.path, recorder.Code, recorder.Body.String())
		}
		if recorder.Body.String() != "{\"message\":\"not found\"}\n" {
			t.Errorf("%s %s: body = %q, want the shared not-found body",
				endpoint.method, endpoint.path, recorder.Body.String())
		}
	}
	if h.service.calls != 0 {
		t.Fatalf("anonymous requests reached the service %d times", h.service.calls)
	}
}

// TestPullRequestWriteAuthAndCSRF covers the denied paths on a repository
// the caller may see: no session is a 401, a missing or wrong CSRF token
// a 403, and neither reaches the service.
func TestPullRequestWriteAuthAndCSRF(t *testing.T) {
	h := newPullRequestHarness(t)
	// The repository is readable anonymously, as a public one is.
	h.repositories.withViewerLevel(h.row.ID, "", repository.LevelRead)

	for _, test := range []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"no session", map[string]string{}, http.StatusUnauthorized},
		{"invalid session", map[string]string{
			"Authorization": "Bearer nope", api.CSRFTokenHeader: csrfTokenValue,
		}, http.StatusUnauthorized},
		{"missing CSRF", map[string]string{
			"Authorization": "Bearer alice-token",
		}, http.StatusForbidden},
		{"wrong CSRF", map[string]string{
			"Authorization": "Bearer alice-token", api.CSRFTokenHeader: "wrong",
		}, http.StatusForbidden},
	} {
		for _, endpoint := range []struct{ method, path, body string }{
			{"POST", prBase, `{"title":"x","base_ref":"main","head_ref":"feature"}`},
			{"PATCH", prPath, `{"title":"x","version":3}`},
			{"PUT", prPath + "/merge", `{"head_oid":"` + prHeadOID + `"}`},
			{"POST", prPath + "/reviews", `{"state":"approved"}`},
			{"DELETE", prPath + "/auto-merge", ""},
			{"POST", prPath + "/merge-queue", `{}`},
		} {
			recorder := h.doRaw(endpoint.method, endpoint.path, endpoint.body, test.headers)
			if recorder.Code != test.want {
				t.Errorf("%s %s %s: status = %d, want %d: %s",
					test.name, endpoint.method, endpoint.path, recorder.Code, test.want,
					recorder.Body.String())
			}
		}
	}
	if h.service.calls != 0 {
		t.Fatalf("denied requests reached the service %d times", h.service.calls)
	}

	// A read on the same repository needs no session.
	recorder := h.do("GET", prPath, "", "")
	h.wantStatus(recorder, http.StatusOK)
	assertPullRequestShape(t, decodeObject(t, recorder))
}

func TestPullRequestCreateReadUpdateList(t *testing.T) {
	h := newPullRequestHarness(t)

	recorder := h.do("POST", prBase,
		`{"title":"Add the thing","body":"because","base":"main","head":"feature","draft":true}`, "alice")
	h.wantStatus(recorder, http.StatusCreated)
	if location := recorder.Header().Get("Location"); location != prPath {
		t.Fatalf("Location = %q, want %q", location, prPath)
	}
	body := decodeObject(t, recorder)
	assertPullRequestShape(t, body)
	if body["draft"] != true || body["user"].(map[string]any)["login"] != "alice" {
		t.Fatalf("created body = %v", body)
	}
	if h.service.created.BaseRef != "main" || h.service.created.HeadRef != "feature" ||
		h.service.created.HeadRepositoryID != h.row.ID {
		t.Fatalf("create input = %+v", h.service.created)
	}

	// Conflicting ref spellings and unknown fields are refused.
	h.wantStatus(h.do("POST", prBase,
		`{"title":"x","base":"main","base_ref":"dev","head_ref":"feature"}`, "alice"),
		http.StatusUnprocessableEntity)
	h.wantStatus(h.do("POST", prBase,
		`{"title":"x","base_ref":"main","head_ref":"feature","surprise":true}`, "alice"),
		http.StatusUnprocessableEntity)

	recorder = h.do("GET", prPath, "", "bob")
	h.wantStatus(recorder, http.StatusOK)
	assertPullRequestShape(t, decodeObject(t, recorder))
	h.wantStatus(h.do("GET", prBase+"/99", "", "alice"), http.StatusNotFound)
	h.wantStatus(h.do("GET", prBase+"/abc", "", "alice"), http.StatusNotFound)

	// A text patch must name the version it read.
	h.wantStatus(h.do("PATCH", prPath, `{"title":"Renamed"}`, "alice"),
		http.StatusUnprocessableEntity)
	recorder = h.do("PATCH", prPath, `{"title":"Renamed","version":3}`, "alice")
	h.wantStatus(recorder, http.StatusOK)
	if decodeObject(t, recorder)["title"] != "Renamed" {
		t.Fatalf("patched body = %s", recorder.Body.String())
	}
	// State and draft transitions need no version and are no-ops when
	// they already agree.
	recorder = h.do("PATCH", prPath, `{"draft":true,"state":"open"}`, "alice")
	h.wantStatus(recorder, http.StatusOK)
	if decodeObject(t, recorder)["draft"] != true {
		t.Fatalf("draft patch body = %s", recorder.Body.String())
	}
	recorder = h.do("PATCH", prPath, `{"state":"closed"}`, "alice")
	h.wantStatus(recorder, http.StatusOK)
	closed := decodeObject(t, recorder)
	assertPullRequestShape(t, closed)
	if closed["state"] != "closed" || closed["closed_at"] == nil ||
		closed["closed_by"].(map[string]any)["login"] != "alice" {
		t.Fatalf("closed body = %v", closed)
	}
	h.wantStatus(h.do("PATCH", prPath, `{"state":"merged"}`, "alice"),
		http.StatusUnprocessableEntity)
	h.wantStatus(h.do("PATCH", prPath, `{}`, "alice"), http.StatusUnprocessableEntity)

	// The list defaults to open and pages by the shared contract.
	recorder = h.do("GET", prBase+"?per_page=1", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	items := decodeArray(t, recorder)
	if len(items) != 1 {
		t.Fatalf("list items = %v, want one page of one", items)
	}
	assertPullRequestShape(t, items[0].(map[string]any))
	if link := recorder.Header().Get("Link"); !strings.Contains(link, `rel="next"`) {
		t.Fatalf("Link = %q, want a next relation", link)
	}
	if h.service.listed.State != pullrequest.StateOpen {
		t.Fatalf("list state = %q, want the open default", h.service.listed.State)
	}
	h.wantStatus(h.do("GET", prBase+"?page=0", "", "alice"), http.StatusUnprocessableEntity)
	h.wantStatus(h.do("GET", prBase+"?per_page=nope", "", "alice"), http.StatusUnprocessableEntity)
	// An unknown author has opened nothing.
	recorder = h.do("GET", prBase+"?author=nobody", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	if len(decodeArray(t, recorder)) != 0 {
		t.Fatalf("unknown-author list = %s", recorder.Body.String())
	}
	h.service.listErr = pullrequest.ErrInvalidState
	h.wantStatus(h.do("GET", prBase+"?state=bogus", "", "alice"), http.StatusUnprocessableEntity)
}

func TestPullRequestCompareShape(t *testing.T) {
	h := newPullRequestHarness(t)
	recorder := h.do("GET", "/api/v1/repos/alice/private-repo/compare/main...feature", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	body := decodeObject(t, recorder)
	assertShape(t, body, map[string]string{
		"base_ref": "string", "head_ref": "string", "base_oid": "string",
		"head_oid": "string", "merge_base_oid": "string",
		"ahead_by": "number", "total_commits": "number",
		"changed_files": "number", "additions": "number",
		"deletions": "number", "truncated": "bool", "files": "array",
	})
	if h.service.compared.BaseRef != "main" || h.service.compared.HeadRef != "feature" ||
		!h.service.compared.ReadOnly {
		t.Fatalf("compare input = %+v", h.service.compared)
	}
	// File entries are metadata only in a comparison preview.
	for _, file := range body["files"].([]any) {
		if file.(map[string]any)["patch"] != "" {
			t.Fatalf("compare file carries a patch: %v", file)
		}
	}
	h.wantStatus(h.do("GET", "/api/v1/repos/alice/private-repo/compare/main", "", "alice"),
		http.StatusUnprocessableEntity)
}

// TestPullRequestDiffAndFilesAgreeWithService is the caps assertion: the
// diff response is the service page verbatim, and the file list is the
// same page with only the patch text removed — same files, same
// truncation metadata, same revision.
func TestPullRequestDiffAndFilesAgreeWithService(t *testing.T) {
	h := newPullRequestHarness(t)

	recorder := h.do("GET", prPath+"/diff?per_page=2", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	diff := decodeObject(t, recorder)
	assertShape(t, diff, map[string]string{
		"files": "array", "total_files": "number|null",
		"returned_files": "number", "truncated": "bool",
		"truncation_reason": "string?", "patch_bytes": "number",
		"revision": "object", "next": "object?",
	})
	assertShape(t, diff["revision"].(map[string]any), map[string]string{
		"id": "string?", "base_oid": "string", "head_oid": "string",
		"patch_fingerprint": "string?",
	})
	if h.service.diffInput.Limit != 2 {
		t.Fatalf("diff limit = %d, want the requested page size", h.service.diffInput.Limit)
	}
	if link := recorder.Header().Get("Link"); !strings.Contains(link, `rel="next"`) {
		t.Fatalf("Link = %q, want a next relation", link)
	}

	// The transport added and removed nothing: the body is the service
	// page's own JSON.
	want, err := json.Marshal(h.service.diffPage)
	if err != nil {
		t.Fatal(err)
	}
	var wantObject map[string]any
	if err := json.Unmarshal(want, &wantObject); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(diff) != fmt.Sprint(wantObject) {
		t.Fatalf("diff response = %v\nservice page = %v", diff, wantObject)
	}

	recorder = h.do("GET", prPath+"/files?per_page=2", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	files := decodeObject(t, recorder)
	for _, field := range []string{
		"total_files", "returned_files", "truncated", "truncation_reason", "patch_bytes",
	} {
		if fmt.Sprint(files[field]) != fmt.Sprint(diff[field]) {
			t.Errorf("files %s = %v, diff %s = %v", field, files[field], field, diff[field])
		}
	}
	if fmt.Sprint(files["revision"]) != fmt.Sprint(diff["revision"]) {
		t.Errorf("files revision = %v, diff revision = %v", files["revision"], diff["revision"])
	}
	diffFiles := diff["files"].([]any)
	listedFiles := files["files"].([]any)
	if len(listedFiles) != len(diffFiles) {
		t.Fatalf("files = %d entries, diff = %d", len(listedFiles), len(diffFiles))
	}
	for i := range diffFiles {
		diffFile := diffFiles[i].(map[string]any)
		listedFile := listedFiles[i].(map[string]any)
		assertShape(t, listedFile, map[string]string{
			"path": "string", "old_path": "string", "status": "string",
			"change_type": "string", "old_mode": "string", "new_mode": "string",
			"rename_score": "number", "additions": "number", "deletions": "number",
			"patch": "string", "patch_bytes": "number", "binary": "bool",
			"submodule": "bool", "symlink": "bool", "mode_changed": "bool",
			"truncated": "bool", "patch_deferred": "bool",
			// truncation_reason is omitempty in the shared diff payload.
			"truncation_reason": "string?",
		})
		if listedFile["patch"] != "" {
			t.Errorf("file list entry %d carries a patch", i)
		}
		for field, value := range diffFile {
			if field == "patch" {
				continue
			}
			if fmt.Sprint(listedFile[field]) != fmt.Sprint(value) {
				t.Errorf("file %d field %s: files = %v, diff = %v", i, field, listedFile[field], value)
			}
		}
	}

	// One file by path, patch included; an absent path is a not-found.
	recorder = h.do("GET", prPath+"/files/main.go", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	if decodeObject(t, recorder)["patch"] == "" {
		t.Fatalf("single file lost its patch: %s", recorder.Body.String())
	}
	h.wantStatus(h.do("GET", prPath+"/files/nope.go", "", "alice"), http.StatusNotFound)

	// A later page continues at the offset the page size implies, pinned
	// to the current revision.
	h.do("GET", prPath+"/diff?page=2&per_page=2", "", "alice")
	if h.service.diffInput.After == nil || h.service.diffInput.After.Offset != 2 ||
		h.service.diffInput.After.Revision.HeadOID != prHeadOID {
		t.Fatalf("continuation = %+v", h.service.diffInput.After)
	}
}

var reviewShape = map[string]string{
	"id": "string", "user": "object|null", "state": "string",
	"body": "string", "head_oid": "string", "created_at": "string",
	"updated_at": "string", "dismissal": "object|null",
}

func TestPullRequestReviews(t *testing.T) {
	h := newPullRequestHarness(t)

	recorder := h.do("GET", prPath+"/reviews", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	body := decodeObject(t, recorder)
	assertShape(t, body, map[string]string{
		"aggregate_state": "string", "reviews": "array",
	})
	if body["aggregate_state"] != "approved" {
		t.Fatalf("aggregate = %v", body["aggregate_state"])
	}
	assertShape(t, body["reviews"].([]any)[0].(map[string]any), reviewShape)

	recorder = h.do("GET", prPath+"/reviews/01920000-0000-7000-8000-0000000000b0", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	assertShape(t, decodeObject(t, recorder), reviewShape)
	h.wantStatus(h.do("GET", prPath+"/reviews/nope", "", "alice"), http.StatusNotFound)

	recorder = h.do("POST", prPath+"/reviews", `{"event":"REQUEST_CHANGES","body":"fix it"}`, "bob")
	h.wantStatus(recorder, http.StatusCreated)
	created := decodeObject(t, recorder)
	assertShape(t, created, reviewShape)
	if created["state"] != "changes_requested" ||
		created["user"].(map[string]any)["login"] != "bob" {
		t.Fatalf("created review = %v", created)
	}
	h.wantStatus(h.do("POST", prPath+"/reviews",
		`{"state":"approved","event":"COMMENT"}`, "bob"), http.StatusUnprocessableEntity)
	h.wantStatus(h.do("POST", prPath+"/reviews", `{"event":"LGTM"}`, "bob"),
		http.StatusUnprocessableEntity)

	// The service's refusals map to the contract's statuses.
	h.service.reviewErr = pullrequest.ErrSelfReviewDecision
	h.wantStatus(h.do("POST", prPath+"/reviews", `{"state":"approved"}`, "alice"),
		http.StatusUnprocessableEntity)
	h.service.reviewErr = pullrequest.ErrForbidden
	h.wantStatus(h.do("POST", prPath+"/reviews", `{"state":"comment"}`, "bob"),
		http.StatusForbidden)
}

var reviewCommentShape = map[string]string{
	"id": "string", "thread_id": "string", "user": "object|null",
	"body": "string", "created_at": "string", "edited_at": "string|null",
	"deleted": "bool", "version": "number", "outdated": "bool",
}

var reviewThreadShape = map[string]string{
	"id": "string", "path": "string", "side": "string",
	"start_line": "number|null", "line": "number", "head_oid": "string",
	"outdated": "bool", "resolved": "bool", "resolved_at": "string|null",
	"resolved_by": "object|null", "created_at": "string", "comments": "array",
}

func TestPullRequestReviewComments(t *testing.T) {
	h := newPullRequestHarness(t)
	threadID := "01920000-0000-7000-8000-0000000000b2"
	commentID := "01920000-0000-7000-8000-0000000000b3"

	recorder := h.do("GET", prPath+"/comments", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	threads := decodeArray(t, recorder)
	if len(threads) != 1 {
		t.Fatalf("threads = %v", threads)
	}
	thread := threads[0].(map[string]any)
	assertShape(t, thread, reviewThreadShape)
	assertShape(t, thread["comments"].([]any)[0].(map[string]any), reviewCommentShape)

	// Creating a thread anchors to the current head when none is named.
	recorder = h.do("POST", prPath+"/comments",
		`{"path":"main.go","side":"right","line":9,"body":"and here?"}`, "bob")
	h.wantStatus(recorder, http.StatusCreated)
	created := decodeObject(t, recorder)
	assertShape(t, created, reviewThreadShape)
	if created["head_oid"] != prHeadOID {
		t.Fatalf("created thread head = %v, want the current head", created["head_oid"])
	}

	recorder = h.do("POST", prPath+"/comments/"+threadID+"/replies",
		`{"body":"because reasons"}`, "alice")
	h.wantStatus(recorder, http.StatusCreated)
	assertShape(t, decodeObject(t, recorder), reviewCommentShape)

	h.wantStatus(h.do("PATCH", prPath+"/comments/"+commentID, `{"body":"edited"}`, "bob"),
		http.StatusUnprocessableEntity)
	recorder = h.do("PATCH", prPath+"/comments/"+commentID,
		`{"body":"edited","version":1}`, "bob")
	h.wantStatus(recorder, http.StatusOK)
	edited := decodeObject(t, recorder)
	assertShape(t, edited, reviewCommentShape)
	if edited["version"] != float64(2) || edited["edited_at"] == nil {
		t.Fatalf("edited comment = %v", edited)
	}

	recorder = h.do("POST", prPath+"/threads/"+threadID+"/resolve", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	resolved := decodeObject(t, recorder)
	assertShape(t, resolved, reviewThreadShape)
	if resolved["resolved"] != true || resolved["resolved_by"].(map[string]any)["login"] != "alice" {
		t.Fatalf("resolved thread = %v", resolved)
	}
	// The unresolved filter now excludes it.
	recorder = h.do("GET", prPath+"/comments?unresolved=true", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	for _, item := range decodeArray(t, recorder) {
		if item.(map[string]any)["id"] == threadID {
			t.Fatalf("resolved thread in the unresolved list: %s", recorder.Body.String())
		}
	}
	recorder = h.do("POST", prPath+"/threads/"+threadID+"/unresolve", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	if decodeObject(t, recorder)["resolved"] != false {
		t.Fatalf("unresolved thread = %s", recorder.Body.String())
	}

	h.wantStatus(h.do("DELETE", prPath+"/comments/"+commentID, "", "bob"),
		http.StatusNoContent)
}

func TestPullRequestCheckRunsList(t *testing.T) {
	h := newPullRequestHarness(t)
	recorder := h.do("GET", prPath+"/check-runs", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	runs := decodeArray(t, recorder)
	if len(runs) != 1 {
		t.Fatalf("check runs = %v", runs)
	}
	assertShape(t, runs[0].(map[string]any), map[string]string{
		"name": "string", "head_oid": "string", "status": "string",
		"conclusion": "string|null", "details_url": "string",
		"required": "bool", "created_at": "string", "updated_at": "string",
	})
}

func TestPullRequestMergeAndMergeability(t *testing.T) {
	h := newPullRequestHarness(t)

	recorder := h.do("GET", prPath+"/mergeability", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	body := decodeObject(t, recorder)
	assertShape(t, body, map[string]string{
		"number": "number", "state": "string", "draft": "bool",
		"base_oid": "string", "head_oid": "string", "mergeable": "bool",
		"conflict_state": "string", "conflicting": "bool",
		"conflicting_paths": "array", "conflicting_paths_truncated": "bool",
		"computed_at": "string|null", "guidance": "object|null",
		"reviews": "object", "blocked_checks": "array",
		"allowed_merge_methods": "object",
	})
	assertShape(t, body["reviews"].(map[string]any), map[string]string{
		"satisfied": "bool", "approval_count": "number",
		"author_credited": "bool", "missing_approvals": "number",
		"missing_reviewers": "array", "changes_requested_by": "array",
		"stale_approvals_by": "array", "dismissed_approvals": "array",
	})
	assertShape(t, body["allowed_merge_methods"].(map[string]any), map[string]string{
		"merge": "bool", "squash": "bool", "rebase": "bool",
	})
	blocked := body["blocked_checks"].([]any)[0].(map[string]any)
	assertShape(t, blocked, map[string]string{
		"name": "string", "reason": "string", "conclusion": "string|null",
	})
	if body["conflict_state"] != "unknown" || body["mergeable"] != false {
		t.Fatalf("mergeability = %v", body)
	}

	// A merge must name the head it reviewed.
	recorder = h.do("PUT", prPath+"/merge", `{"method":"squash"}`, "alice")
	h.wantStatus(recorder, http.StatusUnprocessableEntity)
	if errors := decodeObject(t, recorder)["errors"].([]any); len(errors) != 1 ||
		errors[0].(map[string]any)["field"] != "head_oid" {
		t.Fatalf("missing-head error = %s", recorder.Body.String())
	}

	// State conflicts are 409s a client can retry after the state moves.
	for _, err := range []error{
		pullrequest.ErrHeadRefMoved, pullrequest.ErrMergeabilityUnknown,
		pullrequest.ErrMergeConflict, pullrequest.ErrCheckRequirementsUnmet,
		pullrequest.ErrReviewRequirementUnmet, pullrequest.ErrAlreadyMerged,
		pullrequest.ErrDraftNotMergeable,
	} {
		h.service.mergeErr = err
		h.wantStatus(h.do("PUT", prPath+"/merge", `{"head_oid":"`+prHeadOID+`"}`, "alice"),
			http.StatusConflict)
	}
	h.service.mergeErr = pullrequest.ErrForbidden
	h.wantStatus(h.do("PUT", prPath+"/merge", `{"head_oid":"`+prHeadOID+`"}`, "bob"),
		http.StatusForbidden)
	h.service.mergeErr = pullrequest.ErrUnsupportedMergeMethod
	h.wantStatus(h.do("PUT", prPath+"/merge",
		`{"method":"octopus","head_oid":"`+prHeadOID+`"}`, "alice"),
		http.StatusUnprocessableEntity)
	h.service.mergeErr = nil

	recorder = h.do("PUT", prPath+"/merge",
		`{"method":"squash","head_oid":"`+prHeadOID+`"}`, "alice")
	h.wantStatus(recorder, http.StatusOK)
	merged := decodeObject(t, recorder)
	assertPullRequestShape(t, merged)
	if merged["state"] != "merged" || merged["merged"] != true ||
		merged["merge_method"] != "squash" || merged["merge_commit_oid"] == nil ||
		merged["merged_by"].(map[string]any)["login"] != "alice" {
		t.Fatalf("merged body = %v", merged)
	}
	if h.service.merged.ExpectedHeadOID != prHeadOID ||
		h.service.merged.Author.Email != "alice@example.com" {
		t.Fatalf("merge input = %+v", h.service.merged)
	}
}

var autoMergeShape = map[string]string{
	"enabled": "bool", "method": "string|null",
	"requested_by": "object|null", "merged": "bool",
}

var queueShape = map[string]string{
	"queued": "bool", "entry_id": "string|null", "position": "number",
	"method": "string|null", "base_ref": "string|null",
	"base_oid": "string|null", "requested_by": "object|null",
}

func TestPullRequestAutoMergeAndQueue(t *testing.T) {
	h := newPullRequestHarness(t)

	recorder := h.do("GET", prPath+"/auto-merge", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	body := decodeObject(t, recorder)
	assertShape(t, body, autoMergeShape)
	if body["enabled"] != false || body["method"] != nil {
		t.Fatalf("auto-merge state = %v", body)
	}

	recorder = h.do("PUT", prPath+"/auto-merge",
		`{"method":"squash","head_oid":"`+prHeadOID+`"}`, "alice")
	h.wantStatus(recorder, http.StatusOK)
	body = decodeObject(t, recorder)
	assertShape(t, body, autoMergeShape)
	if body["enabled"] != true || body["method"] != "squash" ||
		body["requested_by"].(map[string]any)["login"] != "alice" {
		t.Fatalf("enabled auto-merge = %v", body)
	}
	if h.service.scheduled.ExpectedHeadOID != prHeadOID {
		t.Fatalf("schedule input = %+v", h.service.scheduled)
	}

	recorder = h.do("DELETE", prPath+"/auto-merge", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	if decodeObject(t, recorder)["enabled"] != false {
		t.Fatalf("disabled auto-merge = %s", recorder.Body.String())
	}

	recorder = h.do("GET", prPath+"/merge-queue", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	body = decodeObject(t, recorder)
	assertShape(t, body, queueShape)
	if body["queued"] != false || body["position"] != float64(0) {
		t.Fatalf("queue state = %v", body)
	}

	recorder = h.do("POST", prPath+"/merge-queue", `{"method":"merge"}`, "alice")
	h.wantStatus(recorder, http.StatusCreated)
	body = decodeObject(t, recorder)
	assertShape(t, body, queueShape)
	if body["queued"] != true || body["position"] != float64(2) ||
		body["base_ref"] != "main" || body["entry_id"] == nil {
		t.Fatalf("queued state = %v", body)
	}
}

// TestPullRequestAutoMergeMergedImmediately: enabling auto-merge on a
// ready pull request merges in the same request, and the answer says so.
func TestPullRequestAutoMergeMergedImmediately(t *testing.T) {
	h := newPullRequestHarness(t)
	h.service.mergeOnEnable = true
	recorder := h.do("PUT", prPath+"/auto-merge", `{}`, "alice")
	h.wantStatus(recorder, http.StatusOK)
	body := decodeObject(t, recorder)
	assertShape(t, body, autoMergeShape)
	if body["merged"] != true || body["enabled"] != false {
		t.Fatalf("immediately merged auto-merge = %v", body)
	}
}

func TestPullRequestValidationEdges(t *testing.T) {
	h := newPullRequestHarness(t)
	// Missing refs are a validation error, not a not-found.
	h.wantStatus(h.do("POST", prBase, `{"title":"x"}`, "alice"),
		http.StatusUnprocessableEntity)
	h.wantStatus(h.do("GET", "/api/v1/repos/alice/private-repo/compare", "", "alice"),
		http.StatusUnprocessableEntity)
	// A zero version does not bypass the optimistic-concurrency guard.
	h.wantStatus(h.do("PATCH", prPath, `{"title":"x","version":0}`, "alice"),
		http.StatusUnprocessableEntity)
	// Scheduling with no body at all asks for the defaults.
	recorder := h.do("PUT", prPath+"/auto-merge", "", "alice")
	h.wantStatus(recorder, http.StatusOK)
	if decodeObject(t, recorder)["enabled"] != true {
		t.Fatalf("empty-body auto-merge = %s", recorder.Body.String())
	}
	recorder = h.do("POST", prPath+"/merge-queue", "", "alice")
	h.wantStatus(recorder, http.StatusCreated)
}
