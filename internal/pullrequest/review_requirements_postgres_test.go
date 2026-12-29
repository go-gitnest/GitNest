package pullrequest_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

func TestPostgresReviewRequirement(t *testing.T) {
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
	owner, writer, reader, outsider := addUser("owner"), addUser("writer"), addUser("reader"), addUser("outsider")
	repos := repository.NewService(repository.NewPostgresStore(db))
	repo, err := repos.Create(ctx, repository.CreateInput{
		Actor: owner, OwnerID: owner.UserID, Name: "reviewed", Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, grant := range []repository.GrantInput{
		{Actor: owner, RepoID: repo.ID, UserID: writer.UserID, Role: repository.LevelWrite},
		{Actor: owner, RepoID: repo.ID, UserID: reader.UserID, Role: repository.LevelRead},
	} {
		if _, err := repos.GrantAccess(ctx, grant); err != nil {
			t.Fatal(err)
		}
	}

	store := pullrequest.NewPostgresStore(db)
	comparison := &diffVersionComparison{snapshot: pullrequest.Comparison{
		BaseRepositoryID: repo.ID, HeadRepositoryID: repo.ID, BaseRef: "main", HeadRef: "topic",
		BaseOID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", MergeBaseOID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		HeadOID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}}
	service := pullrequest.NewLifecycleService(repos, store, comparison)
	pr, err := store.Create(ctx, pullrequest.StoreCreate{
		ID: uuid.NewString(), RepositoryID: repo.ID, AuthorID: owner.UserID, Title: "A change", Comparison: comparison.snapshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	read := pullrequest.GetInput{Actor: reader, RepositoryID: repo.ID, Number: pr.Number}
	if got, err := service.GetReviewRequirement(ctx, reader, repo.ID); err != nil || !reflect.DeepEqual(got, pullrequest.ReviewRequirement{}) {
		t.Fatalf("default review requirement = %+v, %v", got, err)
	}

	input := pullrequest.SetReviewRequirementInput{
		Actor: writer, RepositoryID: repo.ID, MinimumApprovals: 1,
		DismissStaleApprovals: true, RequiredReviewerIDs: []string{writer.UserID},
	}
	if _, err := service.SetReviewRequirement(ctx, input); !errors.Is(err, pullrequest.ErrForbidden) {
		t.Fatalf("writer configured requirement: %v", err)
	}
	input.Actor = owner
	written, err := service.SetReviewRequirement(ctx, input)
	want := pullrequest.ReviewRequirement{
		MinimumApprovals: 1, DismissStaleApprovals: true,
		RequiredReviewers: []pullrequest.RequiredReviewer{{UserID: writer.UserID, Username: "writer"}},
	}
	if err != nil || !reflect.DeepEqual(written, want) {
		t.Fatalf("set review requirement = %+v, %v, want %+v", written, err, want)
	}
	for _, actor := range []repository.Principal{outsider, repository.Anonymous()} {
		if got, err := service.GetReviewRequirement(ctx, actor, repo.ID); !errors.Is(err, pullrequest.ErrNotFound) ||
			!reflect.DeepEqual(got, pullrequest.ReviewRequirement{}) {
			t.Fatalf("inaccessible review requirement = %+v, %v", got, err)
		}
		denied := read
		denied.Actor = actor
		if got, err := service.EvaluateReviewRequirement(ctx, denied); !errors.Is(err, pullrequest.ErrNotFound) ||
			!reflect.DeepEqual(got, pullrequest.ReviewRequirementEvaluation{}) {
			t.Fatalf("inaccessible review evaluation = %+v, %v", got, err)
		}
	}

	invalid := input
	invalid.MinimumApprovals = 3
	invalid.RequiredReviewerIDs = []string{uuid.NewString()}
	if _, err := service.SetReviewRequirement(ctx, invalid); !errors.Is(err, pullrequest.ErrInvalidRequiredReviewer) {
		t.Fatalf("configure nonexistent reviewer: %v", err)
	}
	if got, err := service.GetReviewRequirement(ctx, reader, repo.ID); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("read requirement after failed replacement = %+v, %v, want %+v", got, err, want)
	}

	approval, err := service.SubmitReview(ctx, pullrequest.SubmitReviewInput{
		Actor: writer, RepositoryID: repo.ID, Number: pr.Number, State: pullrequest.ReviewStateApproved,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := service.EvaluateReviewRequirement(ctx, read); err != nil || !got.Satisfied || got.ApprovalCount != 1 {
		t.Fatalf("evaluation after approval = %+v, %v", got, err)
	}

	input.MinimumApprovals = 2
	input.AuthorCounts = true
	input.DismissStaleApprovals = false
	input.RequiredReviewerIDs = []string{reader.UserID}
	written, err = service.SetReviewRequirement(ctx, input)
	missing := []pullrequest.RequiredReviewer{{UserID: reader.UserID, Username: "reader"}}
	if err != nil || !written.AuthorCounts || written.DismissStaleApprovals || !slices.Equal(written.RequiredReviewers, missing) {
		t.Fatalf("replace review requirement = %+v, %v", written, err)
	}
	if got, err := service.EvaluateReviewRequirement(ctx, read); err != nil || got.Satisfied ||
		got.ApprovalCount != 1 || !got.AuthorCredited || got.MissingApprovals != 0 || !slices.Equal(got.MissingReviewers, missing) {
		t.Fatalf("evaluation after policy change = %+v, %v", got, err)
	}

	comparison.snapshot.HeadOID = "cccccccccccccccccccccccccccccccccccccccc"
	if _, err := service.RefreshComparison(ctx, pullrequest.RefreshComparisonInput{
		Actor: owner, RepositoryID: repo.ID, Number: pr.Number,
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := service.EvaluateReviewRequirement(ctx, read); err != nil || got.Satisfied ||
		got.HeadOID != comparison.snapshot.HeadOID || got.ApprovalCount != 0 || got.MissingApprovals != 1 ||
		!slices.Equal(got.StaleApprovalsBy, []string{writer.UserID}) || !slices.Equal(got.MissingReviewers, missing) {
		t.Fatalf("evaluation at the new head = %+v, %v", got, err)
	}
	if summary, err := service.ListReviews(ctx, read); err != nil || !slices.Equal(summary.Reviews, []pullrequest.Review{approval}) {
		t.Fatalf("stored reviews after policy and head updates = %+v, %v", summary.Reviews, err)
	}
	entries, err := audit.NewReader(db).ForSubject(ctx, audit.SubjectRepository, repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	updates := 0
	for _, entry := range entries {
		if entry.Action == "repo.review_requirements_updated" {
			if entry.ActorID != owner.UserID || entry.ScopeType != string(audit.ScopeRepository) || entry.ScopeID != repo.ID {
				t.Fatalf("review requirement audit entry = %+v", entry)
			}
			updates++
		}
	}
	if updates != 2 {
		t.Fatalf("review requirement audit entries = %d, want 2", updates)
	}
}
