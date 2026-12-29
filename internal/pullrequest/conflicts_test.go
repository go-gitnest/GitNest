package pullrequest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// A conflicting pull request cannot merge even when reviews and checks
// pass, and a pending computation refuses distinctly instead of reporting
// mergeable. The fixture tree itself is clean, so the refusal can only
// come from the stored conflict gate, not the candidate merge.
func TestMergeConflictGate(t *testing.T) {
	ctx := context.Background()
	f := newMergeFixture(t, false, false)
	f.store.requiredChecks = []string{"build"}
	f.store.checkRuns = []CheckRun{{
		Name: "build", HeadOID: f.git.head,
		Status: CheckStatusCompleted, Conclusion: CheckConclusionSuccess,
	}}

	unknown := ConflictStatus{State: ConflictUnknown, BaseOID: f.git.base, HeadOID: f.git.head}
	f.store.conflicts = &unknown
	if _, err := f.service.Merge(ctx, f.input); !errors.Is(err, ErrMergeabilityUnknown) ||
		errors.Is(err, ErrMergeConflict) {
		t.Fatalf("merge while computing = %v, want %v", err, ErrMergeabilityUnknown)
	}
	f.assertUnpublished(t, f.git.base)

	conflicting := ConflictStatus{
		State: ConflictConflicting, BaseOID: f.git.base, HeadOID: f.git.head,
		ConflictingPaths: []string{"file.txt"},
	}
	f.store.conflicts = &conflicting
	_, err := f.service.Merge(ctx, f.input)
	var conflict *platformgit.MergeConflictError
	if !errors.Is(err, ErrMergeConflict) || !errors.As(err, &conflict) ||
		!slices.Equal(conflict.Paths, []string{"file.txt"}) {
		t.Fatalf("merge conflicting = %v, paths = %+v", err, conflict)
	}
	f.assertUnpublished(t, f.git.base)

	// A result computed for a stale pair is unknown for the current pair,
	// never the stale pair's mergeable.
	stale := ConflictStatus{State: ConflictMergeable, BaseOID: f.git.common, HeadOID: f.git.head}
	f.store.conflicts = &stale
	if _, err := f.service.Merge(ctx, f.input); !errors.Is(err, ErrMergeabilityUnknown) {
		t.Fatalf("merge with stale result = %v, want %v", err, ErrMergeabilityUnknown)
	}
	f.assertUnpublished(t, f.git.base)

	// Once the computation lands mergeable for the current pair, the same
	// merge proceeds.
	f.store.conflicts = nil
	merged, err := f.service.Merge(ctx, f.input)
	if err != nil || merged.State != StateMerged {
		t.Fatalf("merge after mergeable result = %+v, %v", merged, err)
	}
}

type conflictWorkerStoreFake struct {
	*mergeTestStore
	jobs     []pendingMergeability
	recorded map[string]ConflictStatus
	claimed  []string
}

func (s *conflictWorkerStoreFake) listPendingMergeability(context.Context, int) ([]pendingMergeability, error) {
	return s.jobs, nil
}

func (s *conflictWorkerStoreFake) claimMergeability(_ context.Context, job pendingMergeability) (bool, error) {
	s.claimed = append(s.claimed, job.pullRequestID)
	return true, nil
}

func (s *conflictWorkerStoreFake) recordMergeability(_ context.Context, job pendingMergeability, status ConflictStatus) error {
	if s.recorded == nil {
		s.recorded = map[string]ConflictStatus{}
	}
	s.recorded[job.pullRequestID] = status
	return nil
}

// The worker computes the conflicting fixture's exact path list and a clean
// pair's mergeable result through the bounded merge-tree, including a fork
// head. A job that fails stays unrecorded (unknown) and does not block the
// rest of the batch.
func TestMergeabilityWorkerComputesConflicts(t *testing.T) {
	ctx := context.Background()
	conflicting := newMergeFixture(t, true, true)
	clean := newMergeFixture(t, false, false)

	store := &conflictWorkerStoreFake{mergeTestStore: clean.store, jobs: []pendingMergeability{
		{
			pullRequestID: "broken", repositoryID: mergeTestRepoID,
			baseStorageID: mergeTestRepoID, headStorageID: mergeTestRepoID,
			number: 3, baseOID: strings.Repeat("e", 40), headOID: clean.git.head,
		},
		{
			pullRequestID: "conflicting", repositoryID: mergeTestRepoID,
			baseStorageID: mergeTestRepoID, headStorageID: mergeTestForkID,
			number: 1, baseOID: conflicting.git.base, headOID: conflicting.git.head,
		},
		{
			pullRequestID: "clean", repositoryID: mergeTestRepoID,
			baseStorageID: mergeTestRepoID, headStorageID: mergeTestRepoID,
			number: 2, baseOID: clean.git.base, headOID: clean.git.head,
		},
	}}
	// The fork fixture has its own layout; compute its job through a
	// service bound to that layout, then the rest through the clean one.
	forkStore := &conflictWorkerStoreFake{mergeTestStore: conflicting.store, jobs: store.jobs[1:2]}
	forkWorker := NewMergeabilityWorker(NewMergeService(conflicting.access, forkStore, conflicting.runner, conflicting.git.layout))
	if err := forkWorker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got := forkStore.recorded["conflicting"]
	if got.State != ConflictConflicting || !slices.Equal(got.ConflictingPaths, []string{"file.txt"}) ||
		got.BaseOID != conflicting.git.base || got.HeadOID != conflicting.git.head || got.ComputedAt.IsZero() {
		t.Fatalf("conflicting result = %+v", got)
	}

	store.jobs = []pendingMergeability{store.jobs[0], store.jobs[2]}
	worker := NewMergeabilityWorker(NewMergeService(clean.access, store, clean.runner, clean.git.layout))
	if err := worker.ProcessOnce(ctx); err == nil {
		t.Fatal("ProcessOnce with a broken job returned no error")
	}
	if _, recorded := store.recorded["broken"]; recorded {
		t.Fatal("failed computation was recorded; it must stay unknown")
	}
	if got := store.recorded["clean"]; got.State != ConflictMergeable || len(got.ConflictingPaths) != 0 {
		t.Fatalf("clean result = %+v", got)
	}
	if !slices.Equal(store.claimed, []string{"broken", "clean"}) {
		t.Fatalf("claimed = %v", store.claimed)
	}
}

type conflictStatusStoreFake struct {
	*lifecycleStoreFake
	status ConflictStatus
}

func (s *conflictStatusStoreFake) GetMergeability(context.Context, string) (ConflictStatus, error) {
	return s.status, nil
}

// Reading the conflict status requires read access to the base repository
// and, for a fork head, to the head repository; the denied cases return
// the same not-found as an unreadable repository. The allowed case carries
// the path list and the local resolution commands.
func TestGetConflictStatusAccess(t *testing.T) {
	ctx := context.Background()
	baseOID, headOID := strings.Repeat("a", 40), strings.Repeat("b", 40)
	store := &conflictStatusStoreFake{
		lifecycleStoreFake: newLifecycleStoreFake(),
		status: ConflictStatus{
			State: ConflictConflicting, BaseOID: baseOID, HeadOID: headOID,
			ConflictingPaths: []string{"file.txt"},
		},
	}
	store.rows[1] = PullRequest{
		ID: "pr", Number: 1, RepositoryID: testRepoID, HeadRepositoryID: testForkID,
		BaseRef: "main", HeadRef: "feature",
		ResolvedBaseOID: baseOID, ResolvedHeadOID: headOID, State: StateOpen, Version: 1,
	}
	access := &lifecycleAccessFake{levels: map[string]repository.Level{
		testRepoID: repository.LevelRead, testForkID: repository.LevelRead,
	}}
	service := NewLifecycleService(access, store, nil)
	input := GetInput{Actor: repository.User(testUserID, false), RepositoryID: testRepoID, Number: 1}

	status, err := service.GetConflictStatus(ctx, input)
	if err != nil || status.State != ConflictConflicting ||
		!slices.Equal(status.ConflictingPaths, []string{"file.txt"}) {
		t.Fatalf("conflict status = %+v, %v", status, err)
	}
	wantCommands := []string{
		"git remote add upstream <base-repository-clone-url>",
		"git fetch upstream",
		"git checkout feature",
		"git merge upstream/main",
		"# Resolve the conflicts, then:",
		"git add --all",
		"git commit",
		"git push origin feature",
	}
	if status.Guidance.SameRepository || status.Guidance.BaseRef != "main" ||
		status.Guidance.HeadRef != "feature" || !slices.Equal(status.Guidance.Commands, wantCommands) {
		t.Fatalf("guidance = %+v, want commands %v", status.Guidance, wantCommands)
	}

	delete(access.levels, testForkID)
	if _, err := service.GetConflictStatus(ctx, input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("inaccessible fork head = %v, want %v", err, ErrNotFound)
	}
	access.levels[testForkID] = repository.LevelRead
	delete(access.levels, testRepoID)
	if _, err := service.GetConflictStatus(ctx, input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("inaccessible base = %v, want %v", err, ErrNotFound)
	}

	// A stored result for a stale pair reads as unknown for the current
	// pair, with no paths or guidance carried over.
	access.levels[testRepoID] = repository.LevelRead
	store.status.HeadOID = strings.Repeat("c", 40)
	status, err = service.GetConflictStatus(ctx, input)
	if err != nil || status.State != ConflictUnknown || len(status.ConflictingPaths) != 0 ||
		len(status.Guidance.Commands) != 0 || status.HeadOID != headOID {
		t.Fatalf("stale status = %+v, %v", status, err)
	}
}

func TestConflictGuidanceSameRepository(t *testing.T) {
	guidance := conflictGuidance(PullRequest{
		RepositoryID: "repo", HeadRepositoryID: "repo", BaseRef: "main", HeadRef: "fix#1",
	})
	want := []string{
		"git fetch origin",
		"git checkout 'fix#1'",
		"git merge origin/main",
		"# Resolve the conflicts, then:",
		"git add --all",
		"git commit",
		"git push origin 'fix#1'",
	}
	if !guidance.SameRepository || !slices.Equal(guidance.Commands, want) {
		t.Fatalf("guidance = %+v, want commands %v", guidance, want)
	}
}

// Auto-merge and the queue treat unknown as "wait", never as mergeable,
// and a computed conflict finishes a queue entry with the conflict reason
// while an auto-merge intent stays pending for a resolving head update.
func TestMergeAutomationConflictStates(t *testing.T) {
	ctx := context.Background()

	f := newAutomationFixture(t)
	f.store.conflicts = map[int64]ConflictStatus{1: {
		State: ConflictUnknown, BaseOID: f.git.base, HeadOID: f.git.head,
	}}
	if err := f.service.EnableAutoMerge(ctx, f.schedule(1)); err != nil {
		t.Fatal(err)
	}
	if f.store.prs[1].State != StateOpen || len(f.store.scheduled) != 1 {
		t.Fatalf("unknown auto-merge acted: pr = %+v, scheduled = %+v", f.store.prs[1], f.store.scheduled)
	}
	f.git.assertTarget(t, f.git.base)
	// The computation lands mergeable; the next pass merges.
	delete(f.store.conflicts, 1)
	if err := f.worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if f.store.prs[1].State != StateMerged {
		t.Fatalf("auto-merge after mergeable result = %+v", f.store.prs[1])
	}

	queued := newAutomationFixture(t)
	queued.store.conflicts = map[int64]ConflictStatus{1: {
		State: ConflictUnknown, BaseOID: queued.git.base, HeadOID: queued.git.head,
	}}
	if _, err := queued.service.EnqueueMerge(ctx, queued.schedule(1)); err != nil {
		t.Fatal(err)
	}
	if err := queued.worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if queued.store.prs[1].State != StateOpen || len(queued.store.scheduled) != 1 ||
		len(queued.store.finished) != 0 {
		t.Fatalf("unknown queue entry acted or finished: pr = %+v, scheduled = %+v, finished = %+v",
			queued.store.prs[1], queued.store.scheduled, queued.store.finished)
	}
	queued.store.conflicts[1] = ConflictStatus{
		State: ConflictConflicting, BaseOID: queued.git.base, HeadOID: queued.git.head,
		ConflictingPaths: []string{"file.txt"},
	}
	if err := queued.worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if queued.store.prs[1].State != StateOpen || len(queued.store.scheduled) != 0 ||
		len(queued.store.finished) != 1 || queued.store.finished[0].reason != finishMergeConflict {
		t.Fatalf("conflicting queue entry: pr = %+v, scheduled = %+v, finished = %+v",
			queued.store.prs[1], queued.store.scheduled, queued.store.finished)
	}
	queued.git.assertTarget(t, queued.git.base)
}
