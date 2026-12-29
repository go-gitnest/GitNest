package pullrequest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

const (
	testRepoID = "repo"
	testForkID = "fork"
	testUserID = "user"
)

type lifecycleAccessFake struct {
	levels map[string]repository.Level
}

func (f *lifecycleAccessFake) Require(_ context.Context, _ repository.Principal, id string, required repository.Level) (repository.Repository, repository.Level, error) {
	level := f.levels[id]
	if level == repository.LevelNone {
		return repository.Repository{}, repository.LevelNone, repository.ErrNotFound
	}
	if !level.Allows(required) {
		return repository.Repository{}, level, repository.ErrForbidden
	}
	return repository.Repository{ID: id, StorageID: id}, level, nil
}

type lifecycleComparisonFake struct {
	comparison Comparison
	err        error
	calls      []CompareInput
	onCompare  func(Comparison)
}

func (f *lifecycleComparisonFake) Compare(_ context.Context, input CompareInput) (Comparison, error) {
	f.calls = append(f.calls, input)
	if f.err != nil {
		return Comparison{}, f.err
	}
	result := f.comparison
	result.BaseRepositoryID = input.BaseRepositoryID
	result.HeadRepositoryID = input.HeadRepositoryID
	result.BaseRef = input.BaseRef
	result.HeadRef = input.HeadRef
	if result.BaseOID == "" {
		result.BaseOID = "base-oid"
	}
	if result.HeadOID == "" {
		result.HeadOID = "head-oid"
	}
	if result.MergeBaseOID == "" {
		result.MergeBaseOID = "merge-base"
	}
	if f.onCompare != nil {
		f.onCompare(result)
	}
	return result, nil
}

type lifecycleStoreFake struct {
	next      int64
	rows      map[int64]PullRequest
	events    []audit.Event
	lastList  StoreList
	editCalls []StoreEdit
}

func newLifecycleStoreFake() *lifecycleStoreFake {
	return &lifecycleStoreFake{next: 1, rows: map[int64]PullRequest{}}
}

func (f *lifecycleStoreFake) Create(_ context.Context, input StoreCreate) (PullRequest, error) {
	number := f.next
	f.next++
	pr := PullRequest{
		ID: input.ID, RepositoryID: input.RepositoryID, Number: number, AuthorID: input.AuthorID,
		Title: input.Title, Body: input.Body, BaseRepositoryID: input.Comparison.BaseRepositoryID,
		BaseRef: input.Comparison.BaseRef, HeadRepositoryID: input.Comparison.HeadRepositoryID,
		HeadRef: input.Comparison.HeadRef, ResolvedBaseOID: input.Comparison.BaseOID,
		ResolvedHeadOID: input.Comparison.HeadOID, MergeBaseOID: input.Comparison.MergeBaseOID,
		State: StateOpen, Draft: input.Draft, Version: 1, CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	f.rows[number] = pr
	f.events = append(f.events, input.Event)
	return pr, nil
}

func (f *lifecycleStoreFake) Get(_ context.Context, _ string, number int64) (PullRequest, error) {
	pr, ok := f.rows[number]
	if !ok {
		return PullRequest{}, ErrNotFound
	}
	return pr, nil
}

func (f *lifecycleStoreFake) List(_ context.Context, query StoreList) (Page, error) {
	f.lastList = query
	page := Page{PullRequests: []PullRequest{}}
	for number := f.next - 1; number > 0; number-- {
		if pr, ok := f.rows[number]; ok {
			if query.State != "" && pr.State != query.State {
				continue
			}
			if query.AuthorID != "" && pr.AuthorID != query.AuthorID {
				continue
			}
			if query.BaseRef != "" && pr.BaseRef != query.BaseRef {
				continue
			}
			page.PullRequests = append(page.PullRequests, pr)
		}
	}
	return page, nil
}

func (f *lifecycleStoreFake) Edit(_ context.Context, input StoreEdit) (PullRequest, error) {
	f.editCalls = append(f.editCalls, input)
	pr, ok := f.rows[input.Number]
	if !ok {
		return PullRequest{}, ErrNotFound
	}
	if input.ExpectedVersion != pr.Version {
		return PullRequest{}, ErrConflict
	}
	pr.Title, pr.Body, pr.Version = input.Title, input.Body, pr.Version+1
	if input.Comparison != nil {
		pr.BaseRef = input.Comparison.BaseRef
		pr.ResolvedBaseOID = input.Comparison.BaseOID
		pr.ResolvedHeadOID = input.Comparison.HeadOID
		pr.MergeBaseOID = input.Comparison.MergeBaseOID
		pr.CurrentDiffVersion.PatchFingerprint = comparisonPatchFingerprint(*input.Comparison)
	}
	f.rows[input.Number] = pr
	return pr, nil
}

func (f *lifecycleStoreFake) SetState(_ context.Context, input StoreSetState) (PullRequest, error) {
	pr, ok := f.rows[input.Number]
	if !ok {
		return PullRequest{}, ErrNotFound
	}
	if pr.State != input.Expect {
		return PullRequest{}, ErrAlreadyInState
	}
	pr.State = input.State
	pr.Version++
	f.rows[input.Number] = pr
	f.events = append(f.events, input.Event)
	return pr, nil
}

func (f *lifecycleStoreFake) SetDraft(_ context.Context, input StoreSetDraft) (PullRequest, error) {
	pr, ok := f.rows[input.Number]
	if !ok {
		return PullRequest{}, ErrNotFound
	}
	if pr.Draft != input.Expect {
		return PullRequest{}, ErrAlreadyInState
	}
	pr.Draft = input.Draft
	pr.Version++
	f.rows[input.Number] = pr
	f.events = append(f.events, input.Event)
	return pr, nil
}

func lifecycleFixture() (*LifecycleService, *lifecycleStoreFake, *lifecycleComparisonFake, *lifecycleAccessFake) {
	access := &lifecycleAccessFake{levels: map[string]repository.Level{testRepoID: repository.LevelWrite, testForkID: repository.LevelRead}}
	comparison := &lifecycleComparisonFake{}
	store := newLifecycleStoreFake()
	return NewLifecycleService(access, store, comparison), store, comparison, access
}

func createLifecyclePR(t *testing.T, service *LifecycleService, draft bool) PullRequest {
	t.Helper()
	pr, err := service.Create(context.Background(), CreateInput{
		Actor: repository.User(testUserID, false), RepositoryID: testRepoID,
		BaseRef: "main", HeadRef: "feature", Title: "A change", Body: "details", Draft: draft,
	})
	if err != nil {
		t.Fatal(err)
	}
	return pr
}

func TestCreateRejectsIdenticalRefsAndInvalidComparisonWithoutRows(t *testing.T) {
	service, store, comparison, access := lifecycleFixture()
	_, err := service.Create(context.Background(), CreateInput{
		Actor: repository.User(testUserID, false), RepositoryID: testRepoID,
		BaseRef: "main", HeadRef: "main", Title: "same", Body: "body",
	})
	if !errors.Is(err, ErrIdenticalRefs) || len(comparison.calls) != 0 || len(store.rows) != 0 {
		t.Fatalf("identical refs = %v, calls=%d, rows=%d", err, len(comparison.calls), len(store.rows))
	}
	comparison.err = ErrRefNotFound
	_, err = service.Create(context.Background(), CreateInput{
		Actor: repository.User(testUserID, false), RepositoryID: testRepoID,
		BaseRef: "main", HeadRef: "missing", Title: "missing", Body: "body",
	})
	if !errors.Is(err, ErrRefNotFound) || len(store.rows) != 0 {
		t.Fatalf("invalid ref = %v, rows=%d", err, len(store.rows))
	}
	comparison.err = ErrNotFound
	_, err = service.Create(context.Background(), CreateInput{
		Actor: repository.User(testUserID, false), RepositoryID: testRepoID, HeadRepositoryID: "private-fork",
		BaseRef: "main", HeadRef: "feature", Title: "private", Body: "body",
	})
	if !errors.Is(err, ErrNotFound) || len(store.rows) != 0 {
		t.Fatalf("inaccessible fork = %v, rows=%d", err, len(store.rows))
	}
	access.levels[testRepoID] = repository.LevelNone
	comparison.err = nil
	_, err = service.Create(context.Background(), CreateInput{
		Actor: repository.User(testUserID, false), RepositoryID: testRepoID,
		BaseRef: "main", HeadRef: "feature", Title: "denied", Body: "body",
	})
	if !errors.Is(err, ErrNotFound) || len(store.rows) != 0 {
		t.Fatalf("inaccessible base = %v, rows=%d", err, len(store.rows))
	}
}

func TestDraftReadyCloseAndReopenEmitEventsAndGuardMerge(t *testing.T) {
	service, store, _, _ := lifecycleFixture()
	pr := createLifecyclePR(t, service, true)
	if err := service.CheckMergeable(context.Background(), GetInput{Actor: repository.User(testUserID, false), RepositoryID: testRepoID, Number: pr.Number}); !errors.Is(err, ErrDraftNotMergeable) {
		t.Fatalf("draft mergeability = %v", err)
	}
	ready, err := service.ReadyForReview(context.Background(), SetDraftInput{Actor: repository.User(testUserID, false), RepositoryID: testRepoID, Number: pr.Number})
	if err != nil || ready.Draft {
		t.Fatalf("ready = %+v, %v", ready, err)
	}
	if len(store.events) != 2 || store.events[1].Action != audit.ActionPullRequestReadyForReview {
		t.Fatalf("events = %+v", store.events)
	}
	if _, err := service.Close(context.Background(), CloseInput{Actor: repository.User(testUserID, false), RepositoryID: testRepoID, Number: pr.Number}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Reopen(context.Background(), ReopenInput{Actor: repository.User(testUserID, false), RepositoryID: testRepoID, Number: pr.Number}); err != nil {
		t.Fatal(err)
	}
	if len(store.events) != 4 || store.events[2].Action != audit.ActionPullRequestClosed || store.events[3].Action != audit.ActionPullRequestReopened {
		t.Fatalf("lifecycle events = %+v", store.events)
	}
}

func TestBaseEditRecomparesAndListPassesFilters(t *testing.T) {
	service, store, comparison, _ := lifecycleFixture()
	pr := createLifecyclePR(t, service, false)
	newBase := "release"
	comparison.comparison = Comparison{BaseOID: "new-base", HeadOID: "same-head", MergeBaseOID: "new-merge"}
	updated, err := service.Edit(context.Background(), EditInput{
		Actor: repository.User(testUserID, false), RepositoryID: testRepoID, Number: pr.Number,
		BaseRef: &newBase, ExpectedVersion: pr.Version,
	})
	if err != nil || updated.BaseRef != newBase || updated.ResolvedBaseOID != "new-base" {
		t.Fatalf("base edit = %+v, %v", updated, err)
	}
	if len(comparison.calls) != 2 || len(store.editCalls) != 1 || store.editCalls[0].Comparison == nil {
		t.Fatalf("comparison calls=%d edits=%+v", len(comparison.calls), store.editCalls)
	}
	_, err = service.List(context.Background(), ListInput{
		Actor: repository.User(testUserID, false), RepositoryID: testRepoID,
		State: StateOpen, AuthorID: testUserID, LabelID: "label", MilestoneID: "milestone", BaseRef: newBase,
	})
	if err != nil {
		t.Fatal(err)
	}
	if store.lastList.AuthorID != testUserID || store.lastList.LabelID != "label" || store.lastList.MilestoneID != "milestone" || store.lastList.BaseRef != newBase {
		t.Fatalf("list filters = %+v", store.lastList)
	}
}

func TestRefreshComparisonUsesTheLifecycleSnapshotPathAndReadAuthorization(t *testing.T) {
	service, store, comparison, access := lifecycleFixture()
	pr := createLifecyclePR(t, service, false)
	comparison.comparison = Comparison{BaseOID: "new-base", HeadOID: "new-head", MergeBaseOID: "new-merge"}
	input := RefreshComparisonInput{
		Actor: repository.User(testUserID, false), RepositoryID: testRepoID, Number: pr.Number,
	}
	refreshed, err := service.RefreshComparison(context.Background(), input)
	if err != nil || refreshed.ResolvedHeadOID != "new-head" || len(store.editCalls) != 1 ||
		store.editCalls[0].Comparison == nil || store.editCalls[0].Comparison.PatchFingerprint == "" {
		t.Fatalf("refresh = %+v, err=%v, edits=%+v", refreshed, err, store.editCalls)
	}
	if repeated, err := service.SynchronizeComparison(context.Background(), input); err != nil || !reflect.DeepEqual(repeated, refreshed) || len(store.editCalls) != 1 {
		t.Fatalf("repeated refresh = %+v, err=%v, edits=%+v", repeated, err, store.editCalls)
	}
	access.levels[testRepoID] = repository.LevelNone
	if _, err := service.RefreshComparison(context.Background(), RefreshComparisonInput{
		Actor: repository.User("outsider", false), RepositoryID: testRepoID, Number: pr.Number,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("denied refresh = %v, want ErrNotFound", err)
	}
	if len(comparison.calls) != 3 || len(store.editCalls) != 1 {
		t.Fatalf("denied refresh reached comparison: %d calls", len(comparison.calls))
	}
}

func TestSynchronizeComparisonHandlesConcurrentUpdates(t *testing.T) {
	for _, test := range []struct {
		name       string
		winnerHead string
		wantErr    error
	}{
		{name: "same update", winnerHead: "new-head"},
		{name: "different update", winnerHead: "other-head", wantErr: ErrConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, store, comparison, _ := lifecycleFixture()
			pr := createLifecyclePR(t, service, false)
			comparison.comparison = Comparison{BaseOID: pr.ResolvedBaseOID, HeadOID: "new-head"}
			comparison.onCompare = func(resolved Comparison) {
				resolved.HeadOID = test.winnerHead
				if _, err := store.Edit(t.Context(), StoreEdit{
					RepositoryID: pr.RepositoryID, Number: pr.Number, ExpectedVersion: pr.Version,
					Title: pr.Title, Body: pr.Body, Comparison: &resolved,
				}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := service.SynchronizeComparison(t.Context(), RefreshComparisonInput{
				Actor: repository.User(testUserID, false), RepositoryID: pr.RepositoryID, Number: pr.Number,
			})
			if !errors.Is(err, test.wantErr) || (err == nil && !reflect.DeepEqual(got, store.rows[pr.Number])) {
				t.Fatalf("synchronize with a concurrent update = %+v, %v, want error %v", got, err, test.wantErr)
			}
		})
	}
}
