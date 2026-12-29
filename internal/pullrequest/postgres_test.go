package pullrequest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/issues"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

type diffVersionComparison struct {
	snapshot pullrequest.Comparison
}

func (c *diffVersionComparison) Compare(context.Context, pullrequest.CompareInput) (pullrequest.Comparison, error) {
	return c.snapshot, nil
}

func TestPostgresStoreLifecycleAndSharedNumbering(t *testing.T) {
	schema := postgrestest.NewSchema(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	accounts := identity.NewService(identity.NewPostgresStore(schema.Client.DB), identity.Argon2idHasher{})
	owner, err := accounts.CreateInitialAdmin(ctx, identity.CreateInitialAdminInput{
		Username: "owner", Email: "owner@example.com", Password: "correct horse battery staple",
	})
	if err != nil {
		t.Fatal(err)
	}
	repositories := repository.NewService(repository.NewPostgresStore(schema.Client.DB))
	actor := repository.User(owner.ID, false)
	repo, err := repositories.Create(ctx, repository.CreateInput{
		Actor: actor, OwnerID: owner.ID, Name: "pull-requests",
		Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	headRepo, err := repositories.Create(ctx, repository.CreateInput{
		Actor: actor, OwnerID: owner.ID, Name: "pull-request-head", Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	issueService := issues.NewService(repositories, issues.NewPostgresStore(schema.Client.DB))
	if _, err := issueService.Create(ctx, issues.CreateInput{
		Actor: actor, RepositoryID: headRepo.ID, Title: "issue in the head repository",
	}); err != nil {
		t.Fatal(err)
	}

	store := pullrequest.NewPostgresStore(schema.Client.DB)
	comparison := &diffVersionComparison{snapshot: pullrequest.Comparison{
		BaseRepositoryID: repo.ID, HeadRepositoryID: headRepo.ID, BaseRef: "main", HeadRef: "feature",
		BaseOID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadOID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		MergeBaseOID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Files: []platformgit.DiffFile{{Path: "file.go", OldPath: "file.go",
			Patch: "@@ -1,2 +1,2 @@\n-base line\n+reviewed line\n unchanged\n"}},
	}}
	lifecycle := pullrequest.NewLifecycleService(repositories, store, comparison)
	prID := uuid.NewString()
	pr, err := store.Create(ctx, pullrequest.StoreCreate{
		ID: prID, RepositoryID: repo.ID, AuthorID: owner.ID, Title: "first",
		Comparison: comparison.snapshot,
		Draft:      true,
		Event: audit.Event{
			Action: audit.ActionPullRequestOpened, ActorID: owner.ID, ActorKind: audit.ActorUser,
			ScopeType: audit.ScopePullRequest, ScopeID: prID,
			SubjectType: audit.SubjectPullRequest, SubjectID: prID,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if pr.ID != prID || pr.Number != 1 || pr.State != pullrequest.StateOpen || !pr.Draft {
		t.Fatalf("created pull request = %+v", pr)
	}
	if pr.BaseRepositoryID != repo.ID || pr.HeadRepositoryID != headRepo.ID {
		t.Fatalf("created pull request repositories = %s, %s, want %s, %s", pr.BaseRepositoryID, pr.HeadRepositoryID, repo.ID, headRepo.ID)
	}
	versions, err := store.ListDiffVersions(ctx, pr.ID)
	if err != nil || len(versions) != 1 || versions[0].BaseOID != pr.ResolvedBaseOID ||
		versions[0].HeadOID != pr.ResolvedHeadOID || versions[0].PatchFingerprint == "" ||
		pr.CurrentDiffVersion.ID != versions[0].ID {
		t.Fatalf("created diff versions = %+v, pull request version = %+v, error = %v", versions, pr.CurrentDiffVersion, err)
	}
	anchors := []pullrequest.ReviewAnchor{
		{FilePath: "file.go", Side: pullrequest.DiffSideRight, Line: 1, HeadOID: pr.ResolvedHeadOID},
		{FilePath: "file.go", Side: pullrequest.DiffSideRight, Line: 2, HeadOID: pr.ResolvedHeadOID},
		{FilePath: "file.go", Side: pullrequest.DiffSideRight, StartLine: 1, Line: 2, HeadOID: pr.ResolvedHeadOID},
	}
	const body = "Review comment:\n\n```suggestion\nproposed text\n```"
	createdThreads := make(map[string]pullrequest.ReviewThread)
	for _, anchor := range anchors {
		thread, err := lifecycle.CreateReviewThread(ctx, pullrequest.CreateReviewThreadInput{
			Actor: actor, RepositoryID: repo.ID, Number: pr.Number, DiffVersionID: pr.DiffVersionID,
			Anchor: anchor, Body: body,
		})
		if err != nil || thread.AnchorFingerprint == "" || thread.DiffVersionID != pr.DiffVersionID {
			t.Fatalf("created thread at line %d = %+v, %v", anchor.Line, thread, err)
		}
		createdThreads[thread.ID] = thread
	}
	suggestionInput := pullrequest.GetInput{Actor: actor, RepositoryID: repo.ID, Number: pr.Number}
	suggestions, err := lifecycle.ListReviewSuggestions(ctx, suggestionInput)
	if err != nil || len(suggestions) != len(anchors) {
		t.Fatalf("suggestions before refresh = %+v, %v", suggestions, err)
	}
	for _, suggestion := range suggestions {
		if suggestion.Stale || suggestion.Anchor != createdThreads[suggestion.ThreadID].Anchor {
			t.Fatalf("suggestion before refresh = %+v", suggestion)
		}
	}
	comparison.snapshot.HeadOID = "cccccccccccccccccccccccccccccccccccccccc"
	comparison.snapshot.Files = []platformgit.DiffFile{{Path: "file.go", OldPath: "file.go",
		Patch: "@@ -1,2 +1,2 @@\n-base line\n+replacement line\n unchanged\n"}}
	updated, err := lifecycle.RefreshComparison(ctx, pullrequest.RefreshComparisonInput{
		Actor: actor, RepositoryID: repo.ID, Number: pr.Number,
	})
	if err != nil {
		t.Fatalf("record changed comparison: %v", err)
	}
	versions, err = store.ListDiffVersions(ctx, pr.ID)
	foundUpdatedVersion := false
	for _, version := range versions {
		if version.ID == updated.CurrentDiffVersion.ID && version.HeadOID == comparison.snapshot.HeadOID {
			foundUpdatedVersion = true
		}
	}
	if err != nil || len(versions) != 2 || updated.CurrentDiffVersion.HeadOID != comparison.snapshot.HeadOID || !foundUpdatedVersion {
		t.Fatalf("updated diff versions = %+v, pull request = %+v, error = %v", versions, updated, err)
	}
	threadsInput := pullrequest.ListReviewThreadsInput{Actor: actor, RepositoryID: repo.ID, Number: pr.Number}
	threads, err := lifecycle.ListReviewThreads(ctx, threadsInput)
	if err != nil || len(threads) != len(anchors) {
		t.Fatalf("review threads after refresh = %+v, %v", threads, err)
	}
	for _, thread := range threads {
		original, ok := createdThreads[thread.ID]
		outdated := original.Anchor.Line == 1 || original.Anchor.StartLine == 1
		if !ok || thread.Anchor != original.Anchor || thread.DiffVersionID != original.DiffVersionID ||
			thread.DiffVersion.HeadOID != pr.ResolvedHeadOID || thread.Outdated != outdated ||
			len(thread.Comments) != 1 || thread.Comments[0].ID != original.Comments[0].ID ||
			thread.Comments[0].Outdated != outdated || thread.Comments[0].Body != body {
			t.Errorf("review thread after refresh = %+v, original = %+v", thread, original)
		}
	}
	suggestions, err = lifecycle.ListReviewSuggestions(ctx, suggestionInput)
	if err != nil || len(suggestions) != len(anchors) {
		t.Fatalf("suggestions after refresh = %+v, %v", suggestions, err)
	}
	for _, suggestion := range suggestions {
		stale := suggestion.Anchor.Line == 1 || suggestion.Anchor.StartLine == 1
		if suggestion.Stale != stale || suggestion.DiffVersionID != pr.DiffVersionID {
			t.Errorf("suggestion after refresh = %+v, want stale = %v on original diff version", suggestion, stale)
		}
	}
	threadsInput.Actor = repository.Principal{}
	if threads, err := lifecycle.ListReviewThreads(ctx, threadsInput); !errors.Is(err, pullrequest.ErrNotFound) || len(threads) != 0 {
		t.Fatalf("anonymous historical threads = %+v, %v", threads, err)
	}
	var next int64
	if err := schema.Client.DB.QueryRowContext(ctx, `SELECT next_issue_number FROM repositories WHERE id = $1`, repo.ID).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if next != 2 {
		t.Fatalf("shared issue counter = %d, want 2", next)
	}
	issue, err := issueService.Create(ctx, issues.CreateInput{
		Actor: actor, RepositoryID: repo.ID, Title: "next issue",
	})
	if err != nil {
		t.Fatal(err)
	}
	if issue.Number != 2 {
		t.Fatalf("issue number = %d, want 2 after pull request #1", issue.Number)
	}
	found, err := store.Get(ctx, repo.ID, pr.Number)
	if err != nil || found.ID != pr.ID || !found.Draft {
		t.Fatalf("Get = %+v, %v", found, err)
	}
	ready, err := store.SetDraft(ctx, pullrequest.StoreSetDraft{
		RepositoryID: repo.ID, Number: pr.Number, Draft: false, Expect: true,
		Event: audit.Event{
			Action: audit.ActionPullRequestReadyForReview, ActorID: owner.ID, ActorKind: audit.ActorUser,
			ScopeType: audit.ScopePullRequest, ScopeID: prID, SubjectType: audit.SubjectPullRequest, SubjectID: prID,
		},
	})
	if err != nil || ready.Draft {
		t.Fatalf("ready = %+v, %v", ready, err)
	}
	closed, err := store.SetState(ctx, pullrequest.StoreSetState{
		RepositoryID: repo.ID, Number: pr.Number, State: pullrequest.StateClosed, Expect: pullrequest.StateOpen,
		ActorID: owner.ID,
		Event: audit.Event{
			Action: audit.ActionPullRequestClosed, ActorID: owner.ID, ActorKind: audit.ActorUser,
			ScopeType: audit.ScopePullRequest, ScopeID: prID, SubjectType: audit.SubjectPullRequest, SubjectID: prID,
		},
	})
	if err != nil || closed.State != pullrequest.StateClosed || closed.ClosedAt == nil || closed.ClosedBy != owner.ID {
		t.Fatalf("closed = %+v, %v", closed, err)
	}
	schema.Client.DB.SetMaxOpenConns(1)
	listCtx, cancelList := context.WithTimeout(ctx, 5*time.Second)
	page, err := store.List(listCtx, pullrequest.StoreList{RepositoryID: repo.ID, State: pullrequest.StateClosed, AuthorID: owner.ID})
	cancelList()
	if err != nil || len(page.PullRequests) != 1 || page.PullRequests[0].ID != pr.ID {
		t.Fatalf("list = %+v, %v", page, err)
	}
	events, err := store.Timeline(ctx, pr.ID)
	wantActions := []string{audit.ActionPullRequestOpened, audit.ActionPullRequestReadyForReview, audit.ActionPullRequestClosed}
	if err != nil || len(events) != len(wantActions) {
		t.Fatalf("timeline = %+v, %v", events, err)
	}
	for i, want := range wantActions {
		if events[i].Action != want || events[i].ActorID != owner.ID {
			t.Errorf("timeline event %d = %+v, want action %q by %s", i, events[i], want, owner.ID)
		}
	}

	t.Run("stale edit with one connection", func(t *testing.T) {
		editCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, err := store.Edit(editCtx, pullrequest.StoreEdit{
			RepositoryID: repo.ID, Number: pr.Number, ExpectedVersion: pr.Version, Title: "stale edit",
		})
		if editCtx.Err() != nil {
			t.Fatalf("stale edit waited for the connection until %v", editCtx.Err())
		}
		if !errors.Is(err, pullrequest.ErrConflict) {
			t.Fatalf("stale edit = %v, want version conflict", err)
		}
	})

	t.Run("deleted closing account", func(t *testing.T) {
		reopened, err := store.SetState(ctx, pullrequest.StoreSetState{
			RepositoryID: repo.ID, Number: pr.Number, State: pullrequest.StateOpen, Expect: pullrequest.StateClosed,
		})
		if err != nil || reopened.State != pullrequest.StateOpen || reopened.ClosedAt != nil || reopened.ClosedBy != "" {
			t.Fatalf("reopened = %+v, %v", reopened, err)
		}
		// Isolate the closing account's foreign key from other references to the account.
		closerID := uuid.NewString()
		if _, err := schema.Client.DB.ExecContext(ctx, `
			INSERT INTO users (id, username, username_folded, email, password_hash)
			VALUES ($1, 'closer', 'closer', 'closer@example.com', 'placeholder')`, closerID); err != nil {
			t.Fatal(err)
		}
		closed, err := store.SetState(ctx, pullrequest.StoreSetState{
			RepositoryID: repo.ID, Number: pr.Number, State: pullrequest.StateClosed, Expect: pullrequest.StateOpen,
			ActorID: closerID,
		})
		if err != nil || closed.ClosedBy != closerID || closed.ClosedAt == nil {
			t.Fatalf("closed by second account = %+v, %v", closed, err)
		}
		if _, err := schema.Client.DB.ExecContext(ctx, `DELETE FROM users WHERE id = $1`, closerID); err != nil {
			t.Fatalf("delete closing account: %v", err)
		}
		found, err := store.Get(ctx, repo.ID, pr.Number)
		if err != nil || found.State != pullrequest.StateClosed || found.ClosedBy != "" || found.ClosedAt == nil || !found.ClosedAt.Equal(*closed.ClosedAt) {
			t.Fatalf("pull request after closing account deletion = %+v, %v", found, err)
		}
	})
}
