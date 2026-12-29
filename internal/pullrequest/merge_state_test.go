package pullrequest

import (
	"context"
	"errors"
	"testing"

	"github.com/go-gitnest/GitNest/internal/repository"
)

// The mergeability and automation read models behind the W3.19 API, and
// the explicit-head pin the merge endpoints require.

func TestMergeabilityReportsGates(t *testing.T) {
	f := newAutomationFixture(t)
	ctx := context.Background()
	input := GetInput{Actor: f.actor, RepositoryID: mergeTestRepoID, Number: 1}

	// Computed mergeable with every gate satisfied.
	found, err := f.service.Mergeability(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if !found.Mergeable || found.Evaluation.ConflictState != ConflictMergeable ||
		found.HeadOID != f.git.head || found.BaseOID != f.git.base ||
		!found.AllowedMethods.MergeCommit {
		t.Fatalf("mergeability = %+v", found)
	}

	// A pending computation is unknown, never mergeable.
	f.store.conflicts = map[int64]ConflictStatus{1: {
		State: ConflictUnknown, BaseOID: f.git.base, HeadOID: f.git.head,
	}}
	found, err = f.service.Mergeability(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if found.Mergeable || found.Evaluation.ConflictState != ConflictUnknown {
		t.Fatalf("unknown mergeability = %+v", found)
	}

	// A computed conflict carries paths and guidance.
	f.store.conflicts[1] = ConflictStatus{
		State: ConflictConflicting, BaseOID: f.git.base, HeadOID: f.git.head,
		ConflictingPaths: []string{"file.txt"},
	}
	found, err = f.service.Mergeability(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if found.Mergeable || !found.Evaluation.Conflicting ||
		len(found.Conflicts.Guidance.Commands) == 0 {
		t.Fatalf("conflicting mergeability = %+v", found)
	}

	// A draft is not mergeable even when every gate passes.
	delete(f.store.conflicts, 1)
	f.store.prs[1].Draft = true
	found, err = f.service.Mergeability(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if found.Mergeable || !found.Evaluation.Mergeable || !found.Draft {
		t.Fatalf("draft mergeability = %+v", found)
	}

	// A caller who cannot read the repository learns nothing.
	f.access.levels[mergeTestRepoID] = repository.LevelNone
	if _, err := f.service.Mergeability(ctx, input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unreadable mergeability error = %v, want ErrNotFound", err)
	}
}

func TestAutomationStateReportsIntentAndQueuePosition(t *testing.T) {
	f := newAutomationFixture(t)
	ctx := context.Background()
	input := GetInput{Actor: f.actor, RepositoryID: mergeTestRepoID, Number: 1}

	state, err := f.service.AutomationState(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if state.AutoMerge.Enabled || state.Queue.Queued || state.Queue.Position != 0 {
		t.Fatalf("empty automation state = %+v", state)
	}

	// Queue two pull requests; positions follow insertion order.
	f.addReleasePullRequest(t, 2)
	if _, err := f.service.EnqueueMerge(ctx, f.schedule(2)); err != nil {
		t.Fatal(err)
	}
	entryID, err := f.service.EnqueueMerge(ctx, f.schedule(1))
	if err != nil {
		t.Fatal(err)
	}
	state, err = f.service.AutomationState(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Queue.Queued || state.Queue.Position != 2 || state.Queue.EntryID != entryID ||
		state.Queue.BaseRef != "main" || state.Queue.BaseOID != f.git.base {
		t.Fatalf("queued automation state = %+v", state)
	}

	// A blocked auto-merge intent reads as enabled until disabled; a
	// disabled intent awaiting cleanup reads as not enabled.
	f.store.requiredChecks[1] = []string{"build"}
	if err := f.service.EnableAutoMerge(ctx, f.schedule(1)); err != nil {
		t.Fatal(err)
	}
	state, err = f.service.AutomationState(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if !state.AutoMerge.Enabled || state.AutoMerge.Method != MergeMethodCommit {
		t.Fatalf("auto-merge automation state = %+v", state)
	}
	if err := f.service.DisableAutoMerge(ctx, f.disable(1)); err != nil {
		t.Fatal(err)
	}
	state, err = f.service.AutomationState(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if state.AutoMerge.Enabled {
		t.Fatalf("disabled automation state = %+v", state)
	}
}

func TestMergeHeadPinRefusesMovedHead(t *testing.T) {
	f := newAutomationFixture(t)
	ctx := context.Background()
	stale := "0000000000000000000000000000000000000000"

	merge := f.schedule(1)
	merge.ExpectedHeadOID = stale
	if err := f.service.EnableAutoMerge(ctx, merge); !errors.Is(err, ErrHeadRefMoved) {
		t.Fatalf("schedule with a stale head pin = %v, want ErrHeadRefMoved", err)
	}
	if _, err := f.service.EnqueueMerge(ctx, merge); !errors.Is(err, ErrHeadRefMoved) {
		t.Fatalf("enqueue with a stale head pin = %v, want ErrHeadRefMoved", err)
	}
	if len(f.store.scheduled) != 0 {
		t.Fatalf("a refused pin still scheduled work: %+v", f.store.scheduled)
	}

	identity := scheduledIdentity(scheduledMerge{username: "maintainer", email: "maintainer@example.com"})
	if _, err := f.service.Merge(ctx, MergeInput{
		Actor: f.actor, RepositoryID: mergeTestRepoID, Number: 1,
		Method: MergeMethodCommit, ExpectedHeadOID: stale,
		Author: identity, Committer: identity,
	}); !errors.Is(err, ErrHeadRefMoved) {
		t.Fatalf("merge with a stale head pin = %v, want ErrHeadRefMoved", err)
	}
	if f.store.prs[1].State != StateOpen {
		t.Fatalf("a refused merge changed the pull request: %+v", f.store.prs[1])
	}

	// The current head merges.
	merged, err := f.service.Merge(ctx, MergeInput{
		Actor: f.actor, RepositoryID: mergeTestRepoID, Number: 1,
		Method: MergeMethodCommit, ExpectedHeadOID: f.git.head,
		Author: identity, Committer: identity,
	})
	if err != nil {
		t.Fatal(err)
	}
	if merged.State != StateMerged {
		t.Fatalf("merged pull request = %+v", merged)
	}
}
