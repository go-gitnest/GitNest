package pullrequest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

func TestAutoMergeEnableWhenReadyMerges(t *testing.T) {
	f := newAutomationFixture(t)
	ctx := context.Background()
	if err := f.service.EnableAutoMerge(ctx, f.schedule(1)); err != nil {
		t.Fatal(err)
	}
	pr := f.store.prs[1]
	if pr.State != StateMerged || pr.MergeCommitOID == "" || pr.MergedBy != testUserID {
		t.Fatalf("pull request after enabling auto-merge = %+v", pr)
	}
	f.git.assertTarget(t, pr.MergeCommitOID)
	if len(f.store.scheduled) != 0 {
		t.Fatalf("scheduled actions after merge = %+v", f.store.scheduled)
	}
	if got := f.store.finished; len(got) != 1 || got[0].reason != finishMerged {
		t.Fatalf("finished actions = %+v", got)
	}
}

func TestAutoMergeWaitsForRequirements(t *testing.T) {
	f := newAutomationFixture(t)
	ctx := context.Background()
	f.store.requiredChecks[1] = []string{"build"}
	if err := f.service.EnableAutoMerge(ctx, f.schedule(1)); err != nil {
		t.Fatal(err)
	}
	if f.store.prs[1].State != StateOpen || len(f.store.scheduled) != 1 {
		t.Fatalf("blocked auto-merge merged or vanished: pr = %+v, scheduled = %+v",
			f.store.prs[1], f.store.scheduled)
	}
	f.git.assertTarget(t, f.git.base)

	// The check passes for the current head; the next evaluation merges.
	f.store.checkRuns[1] = []CheckRun{{
		Name: "build", HeadOID: f.git.head,
		Status: CheckStatusCompleted, Conclusion: CheckConclusionSuccess,
	}}
	if err := f.worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if f.store.prs[1].State != StateMerged || len(f.store.scheduled) != 0 {
		t.Fatalf("auto-merge after requirements met: pr = %+v, scheduled = %+v",
			f.store.prs[1], f.store.scheduled)
	}
}

func TestAutoMergeConflictStaysPendingUntilHeadUpdate(t *testing.T) {
	f := newAutomationFixture(t)
	ctx := context.Background()
	conflicting := commitFixture(t, f.git.binary, f.git.basePath, "feature", "conflicting work\n", f.git.common)
	f.store.prs[1].ResolvedHeadOID = conflicting
	if err := f.service.EnableAutoMerge(ctx, f.schedule(1)); err != nil {
		t.Fatal(err)
	}
	if f.store.prs[1].State != StateOpen || len(f.store.scheduled) != 1 {
		t.Fatalf("conflicting auto-merge: pr = %+v, scheduled = %+v", f.store.prs[1], f.store.scheduled)
	}
	f.git.assertTarget(t, f.git.base)

	// A head update resolves the conflict; evaluation merges the new head.
	f.git.git(t, f.git.basePath, "", "update-ref", "refs/heads/feature", f.git.head)
	f.store.prs[1].ResolvedHeadOID = f.git.head
	if err := f.worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if f.store.prs[1].State != StateMerged {
		t.Fatalf("auto-merge after head update = %+v", f.store.prs[1])
	}
}

func TestDisableAutoMergeCancelsPending(t *testing.T) {
	f := newAutomationFixture(t)
	ctx := context.Background()
	f.store.requiredChecks[1] = []string{"build"}
	if err := f.service.EnableAutoMerge(ctx, f.schedule(1)); err != nil {
		t.Fatal(err)
	}
	if err := f.service.DisableAutoMerge(ctx, f.disable(1)); err != nil {
		t.Fatal(err)
	}
	if err := f.service.DisableAutoMerge(ctx, f.disable(1)); err != nil {
		t.Fatalf("disabling twice = %v, want a no-op", err)
	}
	f.store.checkRuns[1] = []CheckRun{{
		Name: "build", HeadOID: f.git.head,
		Status: CheckStatusCompleted, Conclusion: CheckConclusionSuccess,
	}}
	if err := f.worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if f.store.prs[1].State != StateOpen || len(f.store.scheduled) != 0 {
		t.Fatalf("disabled auto-merge still acted: pr = %+v, scheduled = %+v",
			f.store.prs[1], f.store.scheduled)
	}
	f.git.assertTarget(t, f.git.base)
	if got := f.store.finished; len(got) != 1 || got[0].reason != finishDisabled {
		t.Fatalf("finished actions = %+v", got)
	}
}

func TestDisableAutoMergeCancelsInFlightMerge(t *testing.T) {
	f := newAutomationFixture(t)
	ctx := context.Background()
	// Disable after the merge is journaled but before the ref update runs.
	f.store.afterPrepare = func() {
		if err := f.service.DisableAutoMerge(ctx, f.disable(1)); err != nil {
			t.Errorf("disable during merge = %v", err)
		}
	}
	if err := f.service.EnableAutoMerge(ctx, f.schedule(1)); err != nil {
		t.Fatal(err)
	}
	if f.store.prs[1].State != StateOpen || f.store.prs[1].mergePending {
		t.Fatalf("in-flight merge was not cancelled: %+v", f.store.prs[1])
	}
	f.git.assertTarget(t, f.git.base)
	if f.runner.updates != 0 {
		t.Fatalf("ref update calls = %d, want 0", f.runner.updates)
	}
	if err := f.worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.store.scheduled) != 0 || f.store.prs[1].State != StateOpen {
		t.Fatalf("disabled intent survived cleanup: scheduled = %+v, pr = %+v",
			f.store.scheduled, f.store.prs[1])
	}
}

func TestMergeQueueInsertionOrder(t *testing.T) {
	f := newAutomationFixture(t)
	ctx := context.Background()
	f.addReleasePullRequest(t, 2)
	// Enqueue in reverse number order; the queue must keep insertion order.
	second, err := f.service.EnqueueMerge(ctx, f.schedule(2))
	if err != nil {
		t.Fatal(err)
	}
	first, err := f.service.EnqueueMerge(ctx, f.schedule(1))
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.service.EnqueueMerge(ctx, f.schedule(1))
	if err != nil || again != first {
		t.Fatalf("re-enqueue = %q, %v; want the existing entry %q", again, err, first)
	}
	if second == first || len(f.store.scheduled) != 2 {
		t.Fatalf("queue entries = %+v", f.store.scheduled)
	}
	if err := f.worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if f.store.prs[1].State != StateMerged || f.store.prs[2].State != StateMerged {
		t.Fatalf("queued pull requests = %+v, %+v", f.store.prs[1], f.store.prs[2])
	}
	var order []int64
	for _, done := range f.store.finished {
		if done.reason != finishMerged {
			t.Fatalf("finished action = %+v", done)
		}
		order = append(order, done.number)
	}
	if !slices.Equal(order, []int64{2, 1}) {
		t.Fatalf("merge order = %v, want insertion order [2 1]", order)
	}
	if got := revParseRef(t, f.git.binary, f.git.basePath, "release"); got != f.store.prs[2].MergeCommitOID {
		t.Fatalf("release = %s, want %s", got, f.store.prs[2].MergeCommitOID)
	}
}

func TestMergeQueueStaleBaseRejected(t *testing.T) {
	t.Run("target pushed after enqueue", func(t *testing.T) {
		f := newAutomationFixture(t)
		ctx := context.Background()
		if _, err := f.service.EnqueueMerge(ctx, f.schedule(1)); err != nil {
			t.Fatal(err)
		}
		pushed := commitFixture(t, f.git.binary, f.git.basePath, "main", "pushed\n", f.git.base)
		if err := f.worker.ProcessOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if f.store.prs[1].State != StateOpen || len(f.store.scheduled) != 0 {
			t.Fatalf("stale entry merged or stayed: pr = %+v, scheduled = %+v",
				f.store.prs[1], f.store.scheduled)
		}
		f.git.assertTarget(t, pushed)
		if got := f.store.finished; len(got) != 1 || got[0].reason != finishStaleBase {
			t.Fatalf("finished actions = %+v", got)
		}
	})

	t.Run("earlier queue entry moved the target", func(t *testing.T) {
		f := newAutomationFixture(t)
		ctx := context.Background()
		head := f.makeHead(t, "feature-2", "second.txt")
		f.addPullRequest(2, "main", "feature-2", head, f.git.base)
		for _, number := range []int64{1, 2} {
			if _, err := f.service.EnqueueMerge(ctx, f.schedule(number)); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.worker.ProcessOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if f.store.prs[1].State != StateMerged || f.store.prs[2].State != StateOpen {
			t.Fatalf("pull requests = %+v, %+v", f.store.prs[1], f.store.prs[2])
		}
		f.git.assertTarget(t, f.store.prs[1].MergeCommitOID)
		want := []finishedAction{{number: 1, queue: true, reason: finishMerged},
			{number: 2, queue: true, reason: finishStaleBase}}
		if !slices.Equal(f.store.finished, want) {
			t.Fatalf("finished actions = %+v, want %+v", f.store.finished, want)
		}
	})
}

func TestMergeQueueFailureDoesNotBlockLater(t *testing.T) {
	f := newAutomationFixture(t)
	ctx := context.Background()
	conflicting := commitFixture(t, f.git.binary, f.git.basePath, "feature", "conflicting work\n", f.git.common)
	f.store.prs[1].ResolvedHeadOID = conflicting
	f.addReleasePullRequest(t, 2)
	for _, number := range []int64{1, 2} {
		if _, err := f.service.EnqueueMerge(ctx, f.schedule(number)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if f.store.prs[1].State != StateOpen || f.store.prs[2].State != StateMerged {
		t.Fatalf("pull requests = %+v, %+v", f.store.prs[1], f.store.prs[2])
	}
	f.git.assertTarget(t, f.git.base)
	want := []finishedAction{{number: 1, queue: true, reason: finishMergeConflict},
		{number: 2, queue: true, reason: finishMerged}}
	if !slices.Equal(f.store.finished, want) {
		t.Fatalf("finished actions = %+v, want %+v", f.store.finished, want)
	}
	// The failure is in the audit ledger with its reason.
	var removed *audit.Event
	for i := range f.store.events {
		if f.store.events[i].Action == audit.ActionMergeQueueEntryRemoved &&
			f.store.events[i].Detail["number"] == int64(1) {
			removed = &f.store.events[i]
		}
	}
	if removed == nil || removed.Detail["reason"] != finishMergeConflict {
		t.Fatalf("queue removal audit event = %+v", removed)
	}
}

func TestMergeAutomationWorkerRestart(t *testing.T) {
	t.Run("pending entries survive a restart", func(t *testing.T) {
		f := newAutomationFixture(t)
		ctx := context.Background()
		f.addReleasePullRequest(t, 2)
		if _, err := f.service.EnqueueMerge(ctx, f.schedule(1)); err != nil {
			t.Fatal(err)
		}
		f.store.requiredChecks[2] = []string{"build"}
		if err := f.service.EnableAutoMerge(ctx, f.schedule(2)); err != nil {
			t.Fatal(err)
		}
		// The first worker stops without processing; a new worker over the
		// same store picks everything up exactly once.
		restarted := NewMergeAutomationWorker(NewMergeService(f.access, f.store, f.runner, f.git.layout))
		f.store.checkRuns[2] = []CheckRun{{
			Name: "build", HeadOID: f.store.prs[2].ResolvedHeadOID,
			Status: CheckStatusCompleted, Conclusion: CheckConclusionSuccess,
		}}
		if err := restarted.ProcessOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if f.store.prs[1].State != StateMerged || f.store.prs[2].State != StateMerged ||
			len(f.store.scheduled) != 0 || f.runner.updates != 2 {
			t.Fatalf("after restart: prs = %+v, %+v; scheduled = %+v; updates = %d",
				f.store.prs[1], f.store.prs[2], f.store.scheduled, f.runner.updates)
		}
		if err := restarted.ProcessOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if f.runner.updates != 2 || len(f.store.finished) != 2 {
			t.Fatalf("second pass duplicated work: updates = %d, finished = %+v",
				f.runner.updates, f.store.finished)
		}
	})

	t.Run("interrupted publication reconciles after restart", func(t *testing.T) {
		f := newAutomationFixture(t)
		ctx := context.Background()
		if _, err := f.service.EnqueueMerge(ctx, f.schedule(1)); err != nil {
			t.Fatal(err)
		}
		f.store.failAfterPublish = true
		if err := f.worker.ProcessOnce(ctx); !errors.Is(err, ErrMergePending) {
			t.Fatalf("interrupted pass = %v, want %v", err, ErrMergePending)
		}
		published := revParseRef(t, f.git.binary, f.git.basePath, "main")
		if published == f.git.base || len(f.store.scheduled) != 1 {
			t.Fatalf("interrupted state: target = %s, scheduled = %+v", published, f.store.scheduled)
		}
		restarted := NewMergeAutomationWorker(NewMergeService(f.access, f.store, f.runner, f.git.layout))
		if err := restarted.ProcessOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if f.store.prs[1].State != StateMerged || f.store.prs[1].MergeCommitOID != published ||
			len(f.store.scheduled) != 0 || f.runner.updates != 1 {
			t.Fatalf("reconciled after restart: pr = %+v, scheduled = %+v, updates = %d",
				f.store.prs[1], f.store.scheduled, f.runner.updates)
		}
	})
}

func TestMergeAutomationDenied(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup func(*automationFixture) repository.Principal
		want  error
	}{
		{"read only", func(f *automationFixture) repository.Principal {
			f.access.levels[mergeTestRepoID] = repository.LevelRead
			return f.actor
		}, ErrForbidden},
		{"private repository", func(f *automationFixture) repository.Principal {
			delete(f.access.levels, mergeTestRepoID)
			return f.actor
		}, ErrNotFound},
		{"anonymous", func(f *automationFixture) repository.Principal {
			return repository.Anonymous()
		}, ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAutomationFixture(t)
			actor := tc.setup(&f)
			input := f.schedule(1)
			input.Actor = actor
			if err := f.service.EnableAutoMerge(ctx, input); !errors.Is(err, tc.want) {
				t.Fatalf("enable auto-merge = %v, want %v", err, tc.want)
			}
			if _, err := f.service.EnqueueMerge(ctx, input); !errors.Is(err, tc.want) {
				t.Fatalf("enqueue merge = %v, want %v", err, tc.want)
			}
			disable := f.disable(1)
			disable.Actor = actor
			if err := f.service.DisableAutoMerge(ctx, disable); !errors.Is(err, tc.want) {
				t.Fatalf("disable auto-merge = %v, want %v", err, tc.want)
			}
			if len(f.store.scheduled) != 0 || f.store.prs[1].State != StateOpen {
				t.Fatalf("denied scheduling left state: scheduled = %+v, pr = %+v",
					f.store.scheduled, f.store.prs[1])
			}
			f.git.assertTarget(t, f.git.base)
		})
	}

	t.Run("access revoked after enabling", func(t *testing.T) {
		f := newAutomationFixture(t)
		f.store.requiredChecks[1] = []string{"build"}
		if err := f.service.EnableAutoMerge(ctx, f.schedule(1)); err != nil {
			t.Fatal(err)
		}
		f.access.levels[mergeTestRepoID] = repository.LevelRead
		f.store.checkRuns[1] = []CheckRun{{
			Name: "build", HeadOID: f.git.head,
			Status: CheckStatusCompleted, Conclusion: CheckConclusionSuccess,
		}}
		if err := f.worker.ProcessOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if f.store.prs[1].State != StateOpen || len(f.store.scheduled) != 0 {
			t.Fatalf("revoked auto-merge acted: pr = %+v, scheduled = %+v",
				f.store.prs[1], f.store.scheduled)
		}
		f.git.assertTarget(t, f.git.base)
		if got := f.store.finished; len(got) != 1 || got[0].reason != finishAccessRevoked {
			t.Fatalf("finished actions = %+v", got)
		}
	})
}

type automationFixture struct {
	git     mergeGitFixture
	service *MergeService
	worker  *MergeAutomationWorker
	runner  *mergeTestRunner
	access  *lifecycleAccessFake
	store   *automationStoreFake
	actor   repository.Principal
}

func newAutomationFixture(t *testing.T) automationFixture {
	t.Helper()
	git := newMergeGitFixture(t, mergeTestRepoID, mergeTestRepoID, false)
	access := &lifecycleAccessFake{levels: map[string]repository.Level{mergeTestRepoID: repository.LevelWrite}}
	store := &automationStoreFake{
		prs: map[int64]*PullRequest{}, attempts: map[int64]MergeAttempt{},
		methods:        AllowedMergeMethods{MergeCommit: true, Squash: true, Rebase: true},
		requiredChecks: map[int64][]string{}, checkRuns: map[int64][]CheckRun{},
	}
	runner := &mergeTestRunner{Runner: git.runner}
	service := NewMergeService(access, store, runner, git.layout)
	f := automationFixture{
		git: git, service: service, worker: NewMergeAutomationWorker(service),
		runner: runner, access: access, store: store,
		actor: repository.User(testUserID, false),
	}
	f.addPullRequest(1, "main", "feature", git.head, git.base)
	return f
}

func (f automationFixture) schedule(number int64) ScheduleMergeInput {
	return ScheduleMergeInput{
		Actor: f.actor, RepositoryID: mergeTestRepoID, Number: number, Method: MergeMethodCommit,
	}
}

func (f automationFixture) disable(number int64) DisableAutoMergeInput {
	return DisableAutoMergeInput{Actor: f.actor, RepositoryID: mergeTestRepoID, Number: number}
}

func (f automationFixture) addPullRequest(number int64, baseRef, headRef, headOID, baseOID string) {
	f.store.prs[number] = &PullRequest{
		ID: fmt.Sprintf("pr-%d", number), Number: number, RepositoryID: mergeTestRepoID,
		HeadRepositoryID: mergeTestRepoID, AuthorID: "author",
		Title: fmt.Sprintf("Change %d", number), BaseRef: baseRef, HeadRef: headRef,
		ResolvedBaseOID: baseOID, ResolvedHeadOID: headOID, MergeBaseOID: f.git.common,
		State: StateOpen, Version: 1,
	}
}

// makeHead creates a non-conflicting head commit adding one file.
func (f automationFixture) makeHead(t *testing.T, branch, file string) string {
	t.Helper()
	blob := f.git.git(t, f.git.basePath, branch+" work\n", "hash-object", "-w", "--stdin")
	baseFile := f.git.git(t, f.git.basePath, "", "ls-tree", f.git.common)
	tree := f.git.git(t, f.git.basePath, baseFile+"\n100644 blob "+blob+"\t"+file+"\n", "mktree")
	oid := f.git.git(t, f.git.basePath, "", "commit-tree", tree, "-p", f.git.common, "-m", branch)
	f.git.git(t, f.git.basePath, "", "update-ref", "refs/heads/"+branch, oid)
	return oid
}

// addReleasePullRequest adds a pull request targeting a release branch at
// the same tip as main, so queue entries for it stay valid while main moves.
func (f automationFixture) addReleasePullRequest(t *testing.T, number int64) {
	t.Helper()
	f.git.git(t, f.git.basePath, "", "update-ref", "refs/heads/release", f.git.base)
	head := f.makeHead(t, fmt.Sprintf("feature-%d", number), fmt.Sprintf("file-%d.txt", number))
	f.addPullRequest(number, "release", fmt.Sprintf("feature-%d", number), head, f.git.base)
}

type finishedAction struct {
	number int64
	queue  bool
	reason string
}

// automationStoreFake is an in-memory MergeStore plus mergeAutomationStore.
// It mirrors the PostgreSQL store's contract, including the publication
// guard, so worker behaviour is tested against the same rules.
type automationStoreFake struct {
	prs            map[int64]*PullRequest
	attempts       map[int64]MergeAttempt
	methods        AllowedMergeMethods
	requiredChecks map[int64][]string
	checkRuns      map[int64][]CheckRun
	// conflicts overrides the snapshot conflict status per pull request;
	// absent reports a computed mergeable result for the current pair.
	conflicts        map[int64]ConflictStatus
	scheduled        []scheduledMerge
	finished         []finishedAction
	events           []audit.Event
	afterPrepare     func()
	failAfterPublish bool
}

func (s *automationStoreFake) Get(_ context.Context, repositoryID string, number int64) (PullRequest, error) {
	pr, ok := s.prs[number]
	if !ok || pr.RepositoryID != repositoryID {
		return PullRequest{}, ErrNotFound
	}
	return *pr, nil
}

func (s *automationStoreFake) GetAllowedMergeMethods(context.Context, string) (AllowedMergeMethods, error) {
	return s.methods, nil
}

func (s *automationStoreFake) SetAllowedMergeMethods(_ context.Context, input StoreSetAllowedMergeMethods) (AllowedMergeMethods, error) {
	s.methods = input.Methods
	return s.methods, nil
}

func (s *automationStoreFake) snapshot(number int64) MergeabilitySnapshot {
	pr := s.prs[number]
	conflicts, ok := s.conflicts[number]
	if !ok {
		conflicts = ConflictStatus{
			State: ConflictMergeable, BaseOID: pr.ResolvedBaseOID, HeadOID: pr.ResolvedHeadOID,
		}
	}
	return MergeabilitySnapshot{
		BaseOID:            pr.ResolvedBaseOID,
		Reviews:            ReviewRequirementSnapshot{HeadOID: pr.ResolvedHeadOID, AuthorID: pr.AuthorID},
		RequiredCheckNames: s.requiredChecks[number], CheckRuns: s.checkRuns[number],
		Conflicts: conflicts,
	}
}

func (s *automationStoreFake) LoadMergeabilitySnapshot(_ context.Context, _ string, number int64) (MergeabilitySnapshot, error) {
	if _, ok := s.prs[number]; !ok {
		return MergeabilitySnapshot{}, ErrNotFound
	}
	return s.snapshot(number), nil
}

func (s *automationStoreFake) PrepareMerge(_ context.Context, pr PullRequest, attempt MergeAttempt) error {
	stored := s.prs[pr.Number]
	if err := stored.Mergeable(); err != nil {
		return err
	}
	if stored.Version != pr.Version {
		return ErrConflict
	}
	stored.mergePending = true
	s.attempts[pr.Number] = attempt
	if s.afterPrepare != nil {
		s.afterPrepare()
	}
	return nil
}

func (s *automationStoreFake) CompleteMerge(_ context.Context, _ string, number int64, attemptID string, publish MergePublication) (PullRequest, error) {
	pr := s.prs[number]
	attempt := s.attempts[number]
	if attemptID != "" && attempt.ID != attemptID {
		return PullRequest{}, ErrConflict
	}
	if !pr.mergePending {
		return *pr, nil
	}
	if attemptID != "" && attempt.ScheduledMerge != nil && !s.scheduledActive(pr.ID, *attempt.ScheduledMerge) {
		pr.mergePending = false
		delete(s.attempts, number)
		return *pr, errScheduledMergeChanged
	}
	applied, err := publish(nil, *pr, attempt, s.snapshot(number), s.methods)
	if err != nil {
		return PullRequest{}, err
	}
	if applied && s.failAfterPublish {
		s.failAfterPublish = false
		return PullRequest{}, errors.New("interrupted after publishing merge")
	}
	if applied {
		pr.State, pr.MergeCommitOID = StateMerged, attempt.CommitOID
		pr.MergeMethod, pr.ReplayedCommitOIDs = attempt.Method, attempt.ReplayedCommitOIDs
		at := attempt.MergedAt
		pr.MergedAt, pr.MergedBy = &at, attempt.ActorID
		pr.Version++
	}
	pr.mergePending = false
	delete(s.attempts, number)
	return *pr, nil
}

func (s *automationStoreFake) scheduledActive(pullRequestID string, key scheduledMergeKey) bool {
	for _, entry := range s.scheduled {
		if entry.key == key && entry.pullRequestID == pullRequestID {
			return !entry.disabled
		}
	}
	return false
}

func (s *automationStoreFake) addScheduledMerge(_ context.Context, pr PullRequest, key scheduledMergeKey, method MergeMethod, actorID string, event audit.Event) (scheduledMerge, error) {
	stored := s.prs[pr.Number]
	if err := stored.Mergeable(); err != nil {
		return scheduledMerge{}, err
	}
	for _, entry := range s.scheduled {
		if entry.pullRequestID == pr.ID && entry.key.Queue == key.Queue {
			if key.Queue {
				return entry, nil // Keep the original place.
			}
			break // Auto-merge re-enable replaces the intent below.
		}
	}
	s.scheduled = slices.DeleteFunc(s.scheduled, func(entry scheduledMerge) bool {
		return entry.pullRequestID == pr.ID && entry.key.Queue == key.Queue
	})
	entry := scheduledMerge{
		key: key, pullRequestID: pr.ID, repositoryID: pr.RepositoryID, storageID: pr.RepositoryID,
		number: pr.Number, actor: repository.User(actorID, false),
		username: "maintainer", email: "maintainer@example.com", method: method,
	}
	if key.Queue {
		entry.baseRef, entry.baseOID = stored.BaseRef, stored.ResolvedBaseOID
	}
	s.scheduled = append(s.scheduled, entry)
	s.events = append(s.events, event)
	return entry, nil
}

func (s *automationStoreFake) disableAutoMerge(_ context.Context, repositoryID string, number int64, event audit.Event) error {
	for i := range s.scheduled {
		entry := &s.scheduled[i]
		if !entry.key.Queue && entry.repositoryID == repositoryID && entry.number == number && !entry.disabled {
			entry.disabled = true
			event.SubjectID = entry.key.ID
			s.events = append(s.events, event)
			return nil
		}
	}
	return nil
}

func (s *automationStoreFake) listScheduledMerges(context.Context) ([]scheduledMerge, error) {
	var entries []scheduledMerge
	for _, queue := range []bool{true, false} {
		for _, entry := range s.scheduled {
			if entry.key.Queue == queue {
				entries = append(entries, entry)
			}
		}
	}
	return entries, nil
}

func (s *automationStoreFake) finishScheduledMerge(_ context.Context, entry scheduledMerge, reason string) error {
	index := slices.IndexFunc(s.scheduled, func(candidate scheduledMerge) bool {
		return candidate.key == entry.key && candidate.pullRequestID == entry.pullRequestID
	})
	if index < 0 {
		return nil
	}
	s.scheduled = slices.Delete(s.scheduled, index, index+1)
	s.finished = append(s.finished, finishedAction{number: entry.number, queue: entry.key.Queue, reason: reason})
	if reason != finishDisabled {
		action, subject := audit.ActionAutoMergeDisabled, audit.SubjectAutoMerge
		if entry.key.Queue {
			action, subject = audit.ActionMergeQueueEntryRemoved, audit.SubjectMergeQueueEntry
		}
		s.events = append(s.events, audit.Event{
			Action: action, ActorKind: audit.ActorSystem,
			ScopeType: audit.ScopeRepository, ScopeID: entry.repositoryID,
			SubjectType: subject, SubjectID: entry.key.ID,
			Detail: map[string]any{
				"pull_request_id": entry.pullRequestID, "number": entry.number, "reason": reason,
			},
		})
	}
	return nil
}
