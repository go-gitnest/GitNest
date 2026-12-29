package pullrequest

import (
	"context"

	"github.com/go-gitnest/GitNest/internal/repository"
)

// Mergeability is the read model behind a mergeability surface: the gate
// evaluation for the pull request's current base/head pair, the durable
// conflict status it was computed from, and the repository's allowed merge
// methods. It is a snapshot, not a promise: the merge itself re-evaluates
// every gate inside its publication transaction.
type Mergeability struct {
	Number int64
	State  State
	Draft  bool
	// BaseOID and HeadOID are the pair the evaluation describes.
	BaseOID string
	HeadOID string
	// Mergeable is the whole answer a surface renders: the lifecycle
	// permits a merge and every gate is satisfied. A draft or closed pull
	// request is never mergeable even when the gates pass.
	Mergeable bool
	// Evaluation carries the per-gate detail: review requirement, blocked
	// checks, and the conflict state (unknown while the computation for
	// this pair is still pending).
	Evaluation MergeabilityEvaluation
	// Conflicts is the normalized conflict status, with local resolution
	// guidance when the pair conflicts.
	Conflicts      ConflictStatus
	AllowedMethods AllowedMergeMethods
}

// Mergeability reports the merge gates for one pull request the caller can
// read. The conflicting paths describe head content, so a fork head requires
// read access to the head repository as well; without it the result is the
// same not-found as an unreadable base repository. Nothing is computed
// inline: a pending conflict computation reports unknown, exactly as the
// merge gate reads it.
func (s *MergeService) Mergeability(ctx context.Context, input GetInput) (Mergeability, error) {
	base, _, err := requireRepository(ctx, s.access, input.Actor, input.RepositoryID, repository.LevelRead)
	if err != nil {
		return Mergeability{}, err
	}
	pr, err := s.store.Get(ctx, base.ID, input.Number)
	if err != nil {
		return Mergeability{}, err
	}
	if _, err := requireMergeHeadRead(ctx, s.access, input.Actor, base, pr.HeadRepositoryID); err != nil {
		return Mergeability{}, err
	}
	snapshot, err := s.store.LoadMergeabilitySnapshot(ctx, base.ID, pr.Number)
	if err != nil {
		return Mergeability{}, err
	}
	methods, err := s.store.GetAllowedMergeMethods(ctx, base.ID)
	if err != nil {
		return Mergeability{}, err
	}
	snapshot.BaseOID = pr.ResolvedBaseOID
	snapshot.Conflicts = snapshot.Conflicts.normalized(pr.ResolvedBaseOID, pr.ResolvedHeadOID)
	conflicts := snapshot.Conflicts
	if conflicts.State == ConflictConflicting {
		conflicts.Guidance = conflictGuidance(pr)
	}
	evaluation := EvaluateMergeability(snapshot)
	return Mergeability{
		Number: pr.Number, State: pr.State, Draft: pr.Draft,
		BaseOID: pr.ResolvedBaseOID, HeadOID: pr.ResolvedHeadOID,
		Mergeable:      pr.CanMerge() && evaluation.Mergeable,
		Evaluation:     evaluation,
		Conflicts:      conflicts,
		AllowedMethods: methods,
	}, nil
}

// AutoMergeState is one pull request's pending auto-merge intent, if any. A
// disabled intent awaiting worker cleanup reads as not enabled: the disable
// already took effect when it was recorded.
type AutoMergeState struct {
	Enabled     bool
	Method      MergeMethod
	RequestedBy string // The requesting account's login, when known.
}

// MergeQueueState is one pull request's place in its repository's merge
// queue, if it holds one. Position is 1-based among the repository's queued
// entries in insertion order and zero when the pull request is not queued.
type MergeQueueState struct {
	Queued      bool
	EntryID     string
	Position    int
	Method      MergeMethod
	BaseRef     string
	BaseOID     string
	RequestedBy string // The requesting account's login, when known.
}

// MergeAutomationState is the pending automation for one pull request: its
// auto-merge intent and its merge-queue entry, which are independent.
type MergeAutomationState struct {
	AutoMerge AutoMergeState
	Queue     MergeQueueState
}

// AutomationState reports the pending auto-merge intent and merge-queue
// entry for one pull request the caller can read. The queue position counts
// only the pull request's own repository, matching the order the worker
// merges in.
func (s *MergeService) AutomationState(ctx context.Context, input GetInput) (MergeAutomationState, error) {
	base, _, err := requireRepository(ctx, s.access, input.Actor, input.RepositoryID, repository.LevelRead)
	if err != nil {
		return MergeAutomationState{}, err
	}
	pr, err := s.store.Get(ctx, base.ID, input.Number)
	if err != nil {
		return MergeAutomationState{}, err
	}
	store, ok := s.store.(mergeAutomationStore)
	if !ok {
		return MergeAutomationState{}, errMergeAutomationStore
	}
	entries, err := store.listScheduledMerges(ctx)
	if err != nil {
		return MergeAutomationState{}, err
	}
	var state MergeAutomationState
	position := 0
	for _, entry := range entries {
		if entry.key.Queue && entry.repositoryID == pr.RepositoryID {
			position++
			if entry.pullRequestID == pr.ID {
				state.Queue = MergeQueueState{
					Queued: true, EntryID: entry.key.ID, Position: position,
					Method: entry.method, BaseRef: entry.baseRef, BaseOID: entry.baseOID,
					RequestedBy: entry.username,
				}
			}
			continue
		}
		if !entry.key.Queue && entry.pullRequestID == pr.ID && !entry.disabled {
			state.AutoMerge = AutoMergeState{
				Enabled: true, Method: entry.method, RequestedBy: entry.username,
			}
		}
	}
	return state, nil
}
