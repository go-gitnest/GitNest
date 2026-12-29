package pullrequest

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

// TestPostgresMergeability exercises the durable job end to end: creation
// enqueues an unknown status that refuses the merge, the worker computes
// the conflicting fixture's paths, a head update resets the status to
// unknown in the same transaction, and only the recomputed mergeable
// result lets the merge through. A superseded pair can neither claim nor
// overwrite the current job.
func TestPostgresMergeability(t *testing.T) {
	db := postgrestest.NewSchema(t).Client.DB
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	ownerID := uuid.NewString()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO users (id, username, username_folded, email, password_hash)
		VALUES ($1, 'owner', 'owner', 'owner@example.com', 'unused')`, ownerID); err != nil {
		t.Fatal(err)
	}
	owner := repository.User(ownerID, false)
	repos := repository.NewService(repository.NewPostgresStore(db))
	repo, err := repos.Create(ctx, repository.CreateInput{
		Actor: owner, OwnerID: ownerID, Name: "conflict-tested", Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	git := newMergeGitFixture(t, repo.StorageID, repo.StorageID, true)
	store := NewPostgresStore(db)
	lifecycle := NewLifecycleService(repos, store, NewComparisonService(repos, git.runner, git.layout))
	pr, err := store.Create(ctx, StoreCreate{
		ID: uuid.NewString(), AuthorID: ownerID, RepositoryID: repo.ID, Title: "Conflicting change",
		Comparison: Comparison{
			BaseRepositoryID: repo.ID, HeadRepositoryID: repo.ID, BaseRef: "main", HeadRef: "feature",
			BaseOID: git.base, HeadOID: git.head, MergeBaseOID: git.common,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	read := GetInput{Actor: owner, RepositoryID: repo.ID, Number: pr.Number}
	service := NewMergeService(repos, store, git.runner, git.layout)
	input := mergeTestInput(owner, repo.ID, pr.Number)

	// Pending computation: unknown, distinguishable from conflicting, and
	// the merge refuses instead of reporting mergeable.
	status, err := lifecycle.GetConflictStatus(ctx, read)
	if err != nil || status.State != ConflictUnknown || len(status.ConflictingPaths) != 0 ||
		len(status.Guidance.Commands) != 0 || status.BaseOID != git.base || status.HeadOID != git.head {
		t.Fatalf("pending status = %+v, %v", status, err)
	}
	if _, err := service.Merge(ctx, input); !errors.Is(err, ErrMergeabilityUnknown) {
		t.Fatalf("merge while computing = %v, want %v", err, ErrMergeabilityUnknown)
	}
	git.assertTarget(t, git.base)

	// A restarted worker over the same database picks the durable job up.
	worker := NewMergeabilityWorker(NewMergeService(repos, NewPostgresStore(db), git.runner, git.layout))
	if err := worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	status, err = lifecycle.GetConflictStatus(ctx, read)
	if err != nil || status.State != ConflictConflicting ||
		!slices.Equal(status.ConflictingPaths, []string{"file.txt"}) || status.ComputedAt.IsZero() {
		t.Fatalf("conflicting status = %+v, %v", status, err)
	}
	if !status.Guidance.SameRepository ||
		!slices.Contains(status.Guidance.Commands, "git merge origin/main") ||
		!slices.Contains(status.Guidance.Commands, "git push origin feature") {
		t.Fatalf("guidance = %+v", status.Guidance)
	}
	// Reviews and checks impose nothing here, so only the conflict gate
	// can refuse this merge.
	_, err = service.Merge(ctx, input)
	var conflict *platformgit.MergeConflictError
	if !errors.Is(err, ErrMergeConflict) || !errors.As(err, &conflict) ||
		!slices.Equal(conflict.Paths, []string{"file.txt"}) {
		t.Fatalf("merge conflicting = %v, paths = %+v", err, conflict)
	}
	git.assertTarget(t, git.base)

	// Resolve locally in the fixture: the head branch moves to a clean
	// commit, and refreshing the comparison resets the status to unknown
	// for the new pair in the same transaction.
	blob := git.git(t, git.basePath, "resolved work\n", "hash-object", "-w", "--stdin")
	baseFile := git.git(t, git.basePath, "", "ls-tree", git.common)
	tree := git.git(t, git.basePath, baseFile+"\n100644 blob "+blob+"\thead.txt\n", "mktree")
	resolvedHead := git.git(t, git.basePath, "", "commit-tree", tree, "-p", git.common, "-m", "resolved")
	git.git(t, git.basePath, "", "update-ref", "refs/heads/feature", resolvedHead)
	refreshed, err := lifecycle.RefreshComparison(ctx, RefreshComparisonInput{
		Actor: owner, RepositoryID: repo.ID, Number: pr.Number,
	})
	if err != nil || refreshed.ResolvedHeadOID != resolvedHead {
		t.Fatalf("refreshed pull request = %+v, %v", refreshed, err)
	}
	status, err = lifecycle.GetConflictStatus(ctx, read)
	if err != nil || status.State != ConflictUnknown || status.HeadOID != resolvedHead ||
		len(status.ConflictingPaths) != 0 {
		t.Fatalf("status after head update = %+v, %v", status, err)
	}
	if _, err := service.Merge(ctx, input); !errors.Is(err, ErrMergeabilityUnknown) {
		t.Fatalf("merge after head update = %v, want %v", err, ErrMergeabilityUnknown)
	}

	// The superseded pair can neither claim the job nor overwrite it.
	staleJob := pendingMergeability{
		pullRequestID: pr.ID, repositoryID: repo.ID,
		baseStorageID: repo.StorageID, headStorageID: repo.StorageID,
		number: pr.Number, baseOID: git.base, headOID: git.head,
	}
	if claimed, err := store.claimMergeability(ctx, staleJob); err != nil || claimed {
		t.Fatalf("claim superseded pair = %t, %v", claimed, err)
	}
	if err := store.recordMergeability(ctx, staleJob, ConflictStatus{
		State: ConflictMergeable, BaseOID: git.base, HeadOID: git.head, ComputedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	status, err = lifecycle.GetConflictStatus(ctx, read)
	if err != nil || status.State != ConflictUnknown || status.HeadOID != resolvedHead {
		t.Fatalf("status after superseded record = %+v, %v", status, err)
	}

	if err := worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	status, err = lifecycle.GetConflictStatus(ctx, read)
	if err != nil || status.State != ConflictMergeable || len(status.ConflictingPaths) != 0 {
		t.Fatalf("resolved status = %+v, %v", status, err)
	}
	merged, err := service.Merge(ctx, input)
	if err != nil || merged.State != StateMerged {
		t.Fatalf("merge after resolution = %+v, %v", merged, err)
	}
	git.assertTarget(t, merged.MergeCommitOID)
}
