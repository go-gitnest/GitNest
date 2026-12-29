package pullrequest

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

func TestPostgresMerge(t *testing.T) {
	for _, tc := range []struct {
		name        string
		method      MergeMethod
		interrupted bool
	}{
		{"merge", MergeMethodCommit, false},
		{"legacy merge journal", MergeMethodCommit, true},
		{"squash", MergeMethodSquash, false},
		{"rebase reconciliation", MergeMethodRebase, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPostgresMerge(t, tc.method, tc.interrupted)
		})
	}
}

func testPostgresMerge(t *testing.T, method MergeMethod, interrupted bool) {
	t.Helper()
	db := postgrestest.NewSchema(t).Client.DB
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
	owner, reviewer := addUser("owner"), addUser("reviewer")
	repos := repository.NewService(repository.NewPostgresStore(db))
	repo, err := repos.Create(ctx, repository.CreateInput{
		Actor: owner, OwnerID: owner.UserID, Name: "merge-tested", Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repos.GrantAccess(ctx, repository.GrantInput{
		Actor: owner, RepoID: repo.ID, UserID: reviewer.UserID, Role: repository.LevelWrite,
	}); err != nil {
		t.Fatal(err)
	}
	git := newMergeGitFixture(t, repo.StorageID, repo.StorageID, false)
	sources := []string{git.head}
	if method == MergeMethodRebase {
		sources = append(sources, git.appendHeadCommit(t))
	}
	store := NewPostgresStore(db)
	lifecycle := NewLifecycleService(repos, store, nil)
	pr, err := store.Create(ctx, StoreCreate{
		ID: uuid.NewString(), AuthorID: owner.UserID, RepositoryID: repo.ID, Title: "Join the branches",
		Comparison: Comparison{
			BaseRepositoryID: repo.ID, HeadRepositoryID: repo.ID, BaseRef: "main", HeadRef: "feature",
			BaseOID: git.base, HeadOID: git.head, MergeBaseOID: git.common,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lifecycle.SetReviewRequirement(ctx, SetReviewRequirementInput{
		Actor: owner, RepositoryID: repo.ID, MinimumApprovals: 1,
	}); err != nil {
		t.Fatal(err)
	}
	var mergeStore MergeStore = store
	if interrupted {
		mergeStore = interruptedMergeStore{store}
	}
	service := NewMergeService(repos, mergeStore, git.runner, git.layout)
	if methods, err := service.GetAllowedMergeMethods(ctx, owner, repo.ID); err != nil ||
		methods != (AllowedMergeMethods{MergeCommit: true}) {
		t.Fatalf("default merge methods = %+v, %v", methods, err)
	}
	input := mergeTestInput(owner, repo.ID, pr.Number)
	input.Method = method
	if method != MergeMethodCommit {
		if _, err := service.Merge(ctx, input); !errors.Is(err, ErrMergeMethodDisabled) {
			t.Fatalf("merge without enabling method = %v, want %v", err, ErrMergeMethodDisabled)
		}
		methods := AllowedMergeMethods{Squash: method == MergeMethodSquash, Rebase: method == MergeMethodRebase}
		settings := SetAllowedMergeMethodsInput{Actor: reviewer, RepositoryID: repo.ID, Methods: methods}
		if _, err := service.SetAllowedMergeMethods(ctx, settings); !errors.Is(err, ErrForbidden) {
			t.Fatalf("writer changing merge methods = %v, want %v", err, ErrForbidden)
		}
		settings.Actor = owner
		if got, err := service.SetAllowedMergeMethods(ctx, settings); err != nil || got != methods {
			t.Fatalf("owner changing merge methods = %+v, %v", got, err)
		}
	}
	if _, err := service.Merge(ctx, input); !errors.Is(err, ErrReviewRequirementUnmet) {
		t.Fatalf("merge without approval = %v, want %v", err, ErrReviewRequirementUnmet)
	}
	git.assertTarget(t, git.base)
	if _, err := lifecycle.SubmitReview(ctx, SubmitReviewInput{
		Actor: reviewer, RepositoryID: repo.ID, Number: pr.Number, State: ReviewStateApproved,
	}); err != nil {
		t.Fatal(err)
	}
	// The conflict computation is a durable job; run the worker so the
	// merge gate has a computed mergeable result for this pair.
	if err := NewMergeabilityWorker(service).ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// The last permission check uses the merge transaction's connection.
	db.SetMaxOpenConns(1)
	merged, err := service.Merge(ctx, input)
	if interrupted {
		if !errors.Is(err, ErrMergePending) {
			t.Fatalf("interrupted merge = %v, want %v", err, ErrMergePending)
		}
		published := revParseRef(t, git.binary, git.basePath, "main")
		pending, err := store.Get(ctx, repo.ID, pr.Number)
		if err != nil || pending.State != StateOpen || !pending.mergePending || pending.MergeCommitOID != "" || published == git.base {
			t.Fatalf("ref = %s, pull request after interruption = %+v, %v", published, pending, err)
		}
		if _, err := lifecycle.Close(ctx, CloseInput{Actor: owner, RepositoryID: repo.ID, Number: pr.Number}); !errors.Is(err, ErrMergePending) {
			t.Fatalf("close during pending merge = %v, want %v", err, ErrMergePending)
		}
		if method == MergeMethodCommit {
			if _, err := db.ExecContext(ctx, `UPDATE pull_requests SET pending_merge = pending_merge - 'method' WHERE id = $1`, pr.ID); err != nil {
				t.Fatal(err)
			}
		}
		recovery := NewMergeService(repos, store, git.runner, git.layout)
		for range 2 {
			merged, err = recovery.ReconcileMerge(ctx, GetInput{Actor: reviewer, RepositoryID: repo.ID, Number: pr.Number})
			if err != nil || merged.MergeCommitOID != published {
				t.Fatalf("reconciled merge = %+v, %v", merged, err)
			}
		}
	} else if err != nil {
		t.Fatal(err)
	}

	if method == MergeMethodCommit {
		git.assertMerged(t, merged, input)
	} else {
		git.assertLinearMerge(t, merged, input, sources)
	}
	if method == MergeMethodCommit && !interrupted {
		// An already-merged W3.12 row has no method after the migration.
		if _, err := db.ExecContext(ctx, `UPDATE pull_requests SET merge_method = NULL WHERE id = $1`, pr.ID); err != nil {
			t.Fatal(err)
		}
	}
	persisted, err := store.Get(ctx, repo.ID, pr.Number)
	if err != nil || persisted.State != StateMerged || persisted.mergePending ||
		persisted.MergeMethod != method || persisted.MergeCommitOID != merged.MergeCommitOID ||
		!slices.Equal(persisted.ReplayedCommitOIDs, merged.ReplayedCommitOIDs) || persisted.MergedBy != owner.UserID ||
		persisted.MergedAt == nil || !persisted.MergedAt.Equal(*merged.MergedAt) ||
		persisted.Version != pr.Version+1 || persisted.DiffVersionID != pr.DiffVersionID {
		t.Fatalf("persisted merge = %+v, %v", persisted, err)
	}
	page, err := store.List(ctx, StoreList{RepositoryID: repo.ID, State: StateMerged})
	if err != nil || len(page.PullRequests) != 1 || page.PullRequests[0].MergeCommitOID != merged.MergeCommitOID {
		t.Fatalf("merged pull requests = %+v, %v", page, err)
	}
	events, err := store.Timeline(ctx, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	var merges int
	for _, event := range events {
		if event.Action == audit.ActionPullRequestMerged {
			merges++
			if event.ActorID != owner.UserID {
				t.Fatalf("merge event actor = %q, want %q", event.ActorID, owner.UserID)
			}
		}
	}
	if merges != 1 {
		t.Fatalf("merge audit event count = %d, want 1", merges)
	}
	var auditedMethod MergeMethod
	if err := db.QueryRowContext(ctx, `SELECT detail->>'method' FROM audit_events WHERE action = $1 AND subject_id = $2`,
		audit.ActionPullRequestMerged, pr.ID).Scan(&auditedMethod); err != nil || auditedMethod != method {
		t.Fatalf("audited merge method = %q, %v", auditedMethod, err)
	}
}

type interruptedMergeStore struct {
	*PostgresStore
}

func (s interruptedMergeStore) CompleteMerge(ctx context.Context, repositoryID string, number int64, attemptID string, publish MergePublication) (PullRequest, error) {
	return s.PostgresStore.CompleteMerge(ctx, repositoryID, number, attemptID,
		func(access AccessService, pr PullRequest, attempt MergeAttempt, snapshot MergeabilitySnapshot, methods AllowedMergeMethods) (bool, error) {
			applied, err := publish(access, pr, attempt, snapshot, methods)
			if applied && err == nil {
				return false, errors.New("interrupted after publishing merge")
			}
			return applied, err
		})
}
