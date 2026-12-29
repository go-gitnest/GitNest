package pullrequest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgresReviewSubmission(t *testing.T) {
	schema := postgrestest.NewSchema(t)
	db := schema.Client.DB
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	addUser := func(name string) repository.Principal {
		t.Helper()
		id := uuid.NewString()
		if _, err := db.ExecContext(ctx, `
			INSERT INTO users (id, username, username_folded, email, password_hash)
			VALUES ($1, $2, $2, $3, 'unused')`, id, name, name+"@example.com"); err != nil {
			t.Fatal(err)
		}
		return repository.User(id, false)
	}
	owner := addUser("owner")
	firstReviewer := addUser("reviewer-a")
	secondReviewer := addUser("reviewer-b")
	repos := repository.NewService(repository.NewPostgresStore(db))
	repo, err := repos.Create(ctx, repository.CreateInput{
		Actor: owner, OwnerID: owner.UserID, Name: "reviewed", Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	store := pullrequest.NewPostgresStore(db)
	service := pullrequest.NewLifecycleService(repos, store, nil)
	comparison := pullrequest.Comparison{
		BaseRepositoryID: repo.ID, HeadRepositoryID: repo.ID, BaseRef: "main", HeadRef: "topic",
		BaseOID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", MergeBaseOID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		HeadOID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	pr, err := store.Create(ctx, pullrequest.StoreCreate{
		ID: uuid.NewString(), RepositoryID: repo.ID, AuthorID: owner.UserID, Title: "A change", Comparison: comparison,
	})
	if err != nil {
		t.Fatal(err)
	}

	read := pullrequest.GetInput{Actor: firstReviewer, RepositoryID: repo.ID, Number: pr.Number}
	if _, err := service.ListReviews(ctx, read); !errors.Is(err, pullrequest.ErrNotFound) {
		t.Fatalf("list private reviews without a grant = %v, want not found", err)
	}
	if _, err := service.SubmitReview(ctx, pullrequest.SubmitReviewInput{
		Actor: firstReviewer, RepositoryID: repo.ID, Number: pr.Number, State: pullrequest.ReviewStateApproved,
	}); !errors.Is(err, pullrequest.ErrNotFound) {
		t.Fatalf("submit private review without a grant = %v, want not found", err)
	}
	for _, reviewer := range []repository.Principal{firstReviewer, secondReviewer} {
		if _, err := repos.GrantAccess(ctx, repository.GrantInput{
			Actor: owner, RepoID: repo.ID, UserID: reviewer.UserID, Role: repository.LevelRead,
		}); err != nil {
			t.Fatal(err)
		}
	}
	submit := func(reviewer repository.Principal, state pullrequest.ReviewState, body string) pullrequest.Review {
		t.Helper()
		review, err := service.SubmitReview(ctx, pullrequest.SubmitReviewInput{
			Actor: reviewer, RepositoryID: repo.ID, Number: pr.Number, State: state, Body: body,
		})
		if err != nil {
			t.Fatal(err)
		}
		return review
	}
	original := submit(firstReviewer, pullrequest.ReviewStateApproved, "")
	if original.HeadOID != pr.ResolvedHeadOID || original.Body != "" || original.CreatedAt.IsZero() {
		t.Fatalf("original review = %+v", original)
	}

	comparison.BaseRef = "release"
	comparison.HeadOID = "cccccccccccccccccccccccccccccccccccccccc"
	updated, err := store.Edit(ctx, pullrequest.StoreEdit{
		RepositoryID: repo.ID, Number: pr.Number, ActorID: owner.UserID, Title: pr.Title,
		ExpectedVersion: pr.Version, Comparison: &comparison,
	})
	if err != nil {
		t.Fatal(err)
	}
	submission := pullrequest.StoreCreateReview{
		Review: pullrequest.Review{
			ID: uuid.NewString(), PullRequestID: pr.ID, ReviewerID: firstReviewer.UserID,
			State: pullrequest.ReviewStateApproved, HeadOID: pr.ResolvedHeadOID,
		},
		ExpectedVersion: updated.Version,
		Event: audit.Event{
			Action: audit.ActionPullRequestReviewSubmitted, ActorID: firstReviewer.UserID, ActorKind: audit.ActorUser,
			ScopeType: audit.ScopePullRequest, ScopeID: pr.ID, SubjectType: audit.SubjectReview,
		},
	}
	submission.Event.SubjectID = submission.Review.ID
	if _, err := store.CreateReview(ctx, submission); !errors.Is(err, pullrequest.ErrConflict) {
		t.Fatalf("submit review for previous head = %v, want conflict", err)
	}
	submission.Review.HeadOID = updated.ResolvedHeadOID
	submission.ExpectedVersion = pr.Version
	if _, err := store.CreateReview(ctx, submission); !errors.Is(err, pullrequest.ErrConflict) {
		t.Fatalf("submit review for previous version = %v, want conflict", err)
	}

	submission.ExpectedVersion = updated.Version
	missingEvent := submission
	missingEvent.Event = audit.Event{}
	if _, err := store.CreateReview(ctx, missingEvent); err == nil {
		t.Fatal("review submission with no audit event succeeded")
	}
	// The review insert succeeds, then the audit insert fails its actor foreign key.
	submission.Event.ActorID = uuid.NewString()
	var pgErr *pgconn.PgError
	if _, err := store.CreateReview(ctx, submission); !errors.As(err, &pgErr) || pgErr.ConstraintName != "audit_events_actor_id_fkey" {
		t.Fatalf("submit review with invalid audit actor = %v, want audit foreign key error", err)
	}

	changes := submit(firstReviewer, pullrequest.ReviewStateChangesRequested, "Please add an example.")
	approval := submit(secondReviewer, pullrequest.ReviewStateApproved, "")
	comment := submit(firstReviewer, pullrequest.ReviewStateComment, "Thanks for the update.")

	summary, err := service.ListReviews(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	if summary.AggregateState != pullrequest.ReviewAggregateChangesRequested ||
		summary.CurrentByReviewer[firstReviewer.UserID].ID != changes.ID ||
		summary.CurrentByReviewer[secondReviewer.UserID].ID != approval.ID {
		t.Fatalf("review summary = %+v", summary)
	}
	wantHistory := []pullrequest.Review{comment, approval, changes, original}
	if len(summary.Reviews) != len(wantHistory) {
		t.Fatalf("review history = %+v, want %d entries", summary.Reviews, len(wantHistory))
	}
	for i, want := range wantHistory {
		got := summary.Reviews[i]
		if got.ID != want.ID || got.Body != want.Body || got.HeadOID != want.HeadOID {
			t.Errorf("review history[%d] = %+v, want %+v", i, got, want)
		}
	}
	if changes.HeadOID != comparison.HeadOID {
		t.Fatalf("new review head = %q, want %q", changes.HeadOID, comparison.HeadOID)
	}

	events, err := service.Timeline(ctx, read)
	if err != nil || len(events) != len(wantHistory) {
		t.Fatalf("timeline = %+v, %v, want %d review events", events, err, len(wantHistory))
	}
	for i, event := range events {
		review := wantHistory[len(wantHistory)-1-i]
		if event.Action != audit.ActionPullRequestReviewSubmitted || event.ActorID != review.ReviewerID {
			t.Errorf("timeline[%d] = %+v, want review submission by %s", i, event, review.ReviewerID)
		}
	}
	entries, err := audit.NewReader(db).ForSubject(ctx, audit.SubjectReview, changes.ID)
	if err != nil || len(entries) != 1 {
		t.Fatalf("audit entries = %+v, %v, want one for the review", entries, err)
	}
	entry := entries[0]
	if entry.ScopeID != pr.ID || entry.Detail["state"] != string(changes.State) || entry.Detail["head_oid"] != changes.HeadOID {
		t.Fatalf("audit entry = %+v", entry)
	}
	if _, hasBody := entry.Detail["body"]; hasBody {
		t.Fatal("review body was recorded in the audit ledger")
	}
}
