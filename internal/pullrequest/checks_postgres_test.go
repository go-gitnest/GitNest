package pullrequest

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

func TestPostgresCheckRuns(t *testing.T) {
	db := postgrestest.NewSchema(t).Client.DB
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	owner := repository.User(uuid.NewString(), false)
	if _, err := db.ExecContext(ctx, `INSERT INTO users (id, username, username_folded, email, password_hash)
		VALUES ($1, 'owner', 'owner', 'owner@example.com', 'unused')`, owner.UserID); err != nil {
		t.Fatal(err)
	}
	repos := repository.NewService(repository.NewPostgresStore(db))
	repo, err := repos.Create(ctx, repository.CreateInput{
		Actor: owner, OwnerID: owner.UserID, Name: "checked", Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	ancestor := strings.Repeat("a", 40)
	comparison := &lifecycleComparisonFake{comparison: Comparison{
		BaseRepositoryID: repo.ID, HeadRepositoryID: repo.ID, BaseRef: "main", HeadRef: "topic",
		BaseOID: ancestor, HeadOID: checkTestHead, MergeBaseOID: ancestor,
	}}
	store := NewPostgresStore(db)
	service := NewLifecycleService(repos, store, comparison)
	pr, err := store.Create(ctx, StoreCreate{
		ID: uuid.NewString(), RepositoryID: repo.ID, AuthorID: owner.UserID, Title: "Add a check", Comparison: comparison.comparison,
	})
	if err != nil {
		t.Fatal(err)
	}
	input := SubmitCheckRunInput{
		Actor: owner, RepositoryID: repo.ID, Number: pr.Number, HeadOID: checkTestHead,
		Name: "test", Status: CheckStatusQueued, Required: true, DetailsURL: "https://example.com/runs/test",
	}
	queued, err := service.SubmitCheckRun(ctx, input)
	if err != nil || queued.ID == "" || !queued.Required || queued.HeadOID != checkTestHead || queued.Conclusion != "" {
		t.Fatalf("queue check = %+v, %v", queued, err)
	}
	input.Required = false
	input.Status, input.Conclusion = CheckStatusCompleted, CheckConclusionSuccess
	passed, err := service.SubmitCheckRun(ctx, input)
	if err != nil || passed.ID != queued.ID || !passed.Required || passed.Conclusion != CheckConclusionSuccess || passed.DetailsURL != input.DetailsURL {
		t.Fatalf("complete same check = %+v, %v", passed, err)
	}
	read := GetInput{Actor: owner, RepositoryID: repo.ID, Number: pr.Number}
	if runs, err := service.ListCheckRuns(ctx, read); err != nil || !reflect.DeepEqual(runs, []CheckRun{passed}) {
		t.Fatalf("list check runs = %+v, %v", runs, err)
	}
	// No mergeability worker has run for this pair, so the conflict gate
	// is unknown and the snapshot must not report mergeable even though
	// the required check passes.
	snapshot, err := store.LoadMergeabilitySnapshot(ctx, repo.ID, pr.Number)
	if evaluation := EvaluateMergeability(snapshot); err != nil || evaluation.Mergeable ||
		evaluation.ConflictState != ConflictUnknown || len(evaluation.BlockedChecks) != 0 {
		t.Fatalf("passing snapshot = %+v, evaluation = %+v, %v", snapshot, evaluation, err)
	}

	newHead := strings.Repeat("c", 40)
	comparison.comparison.HeadOID = newHead
	if _, err := service.RefreshComparison(ctx, RefreshComparisonInput{Actor: owner, RepositoryID: repo.ID, Number: pr.Number}); err != nil {
		t.Fatal(err)
	}
	if runs, err := service.ListCheckRuns(ctx, read); err != nil || len(runs) != 0 {
		t.Fatalf("list at new head = %+v, %v", runs, err)
	}
	if _, err := store.UpsertCheckRun(ctx, StoreCheckRun{Run: passed}); !errors.Is(err, ErrHeadRefMoved) {
		t.Fatalf("stale write after head changed = %v, want %v", err, ErrHeadRefMoved)
	}
	snapshot, err = store.LoadMergeabilitySnapshot(ctx, repo.ID, pr.Number)
	result := EvaluateMergeability(snapshot)
	if err != nil || result.HeadOID != newHead || result.Mergeable ||
		!slices.Equal(result.BlockedChecks, []BlockedCheck{{Name: "test", Reason: CheckMissing}}) {
		t.Fatalf("evaluation at new head = %+v, %v", result, err)
	}
	input.HeadOID = newHead
	current, err := service.SubmitCheckRun(ctx, input)
	if err != nil || current.ID == passed.ID || current.HeadOID != newHead {
		t.Fatalf("report on new head = %+v, %v", current, err)
	}
	snapshot, err = store.LoadMergeabilitySnapshot(ctx, repo.ID, pr.Number)
	if evaluation := EvaluateMergeability(snapshot); err != nil || evaluation.Mergeable ||
		evaluation.ConflictState != ConflictUnknown || len(evaluation.BlockedChecks) != 0 {
		t.Fatalf("snapshot with new passing check = %+v, evaluation = %+v, %v", snapshot, evaluation, err)
	}
}
