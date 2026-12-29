package pullrequest

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type MergeMethod string

const (
	MergeMethodCommit MergeMethod = "merge"
	MergeMethodSquash MergeMethod = "squash"
	MergeMethodRebase MergeMethod = "rebase"
)

var (
	ErrUnsupportedMergeMethod = errors.New("unknown pull-request merge method")
	ErrMergeMethodDisabled    = errors.New("the merge method is disabled for this repository")
	ErrAlreadyMerged          = errors.New("the pull request is already merged")
	ErrBaseRefMoved           = errors.New("the pull-request base branch moved")
	ErrHeadRefMoved           = errors.New("the pull-request head branch moved")
	ErrMergeTargetMismatch    = errors.New("the target branch does not match the recorded merge result")
	ErrIdenticalMergeTips     = errors.New("the pull-request branches point to the same commit")
	ErrMergeConflict          = platformgit.ErrMergeConflict
	ErrNoRebaseCommits        = platformgit.ErrNoRebaseCommits
	ErrReviewRequirementUnmet = errors.New("the pull-request review requirement is not satisfied")
	ErrMergePending           = errors.New("the pull request has a merge awaiting reconciliation")
)

type UnsatisfiedReviewRequirementError struct {
	Evaluation ReviewRequirementEvaluation
}

func (e *UnsatisfiedReviewRequirementError) Error() string { return ErrReviewRequirementUnmet.Error() }
func (e *UnsatisfiedReviewRequirementError) Unwrap() error { return ErrReviewRequirementUnmet }

// MergeAttempt is the durable intent written before Git publishes the commit.
// Its ID distinguishes retries even when they generate the same commit OID.
type MergeAttempt struct {
	ID                 string               `json:"id"`
	Method             MergeMethod          `json:"method,omitempty"`
	CommitOID          string               `json:"commit_oid"` // Final tip for every method.
	ReplayedCommitOIDs []string             `json:"replayed_commit_oids,omitempty"`
	MergedAt           time.Time            `json:"merged_at"`
	ActorID            string               `json:"actor_id"`
	ActorKind          audit.ActorKind      `json:"actor_kind"`
	Request            audit.RequestContext `json:"request"`
	// ScheduledMerge is set when a merge-automation worker journaled this
	// attempt. Publication re-checks that the intent or queue entry is still
	// the same one, so disabling auto-merge (or replacing the intent) before
	// the ref update cancels the merge instead of racing it.
	ScheduledMerge *scheduledMergeKey `json:"scheduled_merge,omitempty"`
}

// MergeStore journals the candidate before publication. CompleteMerge holds
// the PR stable while publish runs. A true result records the merge and its
// audit event. A false result with no error clears the attempt. An error
// retains it. An empty attempt ID reconciles the pending attempt.
type MergeStore interface {
	Get(context.Context, string, int64) (PullRequest, error)
	GetAllowedMergeMethods(context.Context, string) (AllowedMergeMethods, error)
	SetAllowedMergeMethods(context.Context, StoreSetAllowedMergeMethods) (AllowedMergeMethods, error)
	LoadMergeabilitySnapshot(context.Context, string, int64) (MergeabilitySnapshot, error)
	PrepareMerge(ctx context.Context, pr PullRequest, attempt MergeAttempt) error
	CompleteMerge(ctx context.Context, repositoryID string, number int64, attemptID string, publish MergePublication) (PullRequest, error)
}

// MergePublication uses the store's transaction-bound access service when
// supplied, so the final permission check shares the publication transaction.
type MergePublication func(AccessService, PullRequest, MergeAttempt, MergeabilitySnapshot, AllowedMergeMethods) (bool, error)

type MergeRunner interface {
	Runner
	CheckMergeTree(context.Context, platformgit.MergeTreeRequest) (platformgit.MergeTreeResult, error)
	CreateMergeCommit(context.Context, platformgit.MergeCommitRequest) (string, error)
	CreateSquashCommit(context.Context, platformgit.MergeCommitRequest) (string, error)
	CreateRebaseCommits(context.Context, platformgit.MergeCommitRequest) ([]string, error)
	UpdateMergeRef(context.Context, platformgit.MergeRefUpdate) error
	MergeCommitReachable(ctx context.Context, repositoryPath, targetOID, mergeOID string) (bool, error)
}

type MergeService struct {
	access AccessService
	store  MergeStore
	runner MergeRunner
	layout *storage.Layout
}

func NewMergeService(access AccessService, store MergeStore, runner MergeRunner, layout *storage.Layout) *MergeService {
	return &MergeService{access: access, store: store, runner: runner, layout: layout}
}

type MergeInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	Method       MergeMethod
	// ExpectedHeadOID, when set, pins the merge to the head the caller
	// reviewed: a pull request whose recorded head has moved since is
	// refused with ErrHeadRefMoved instead of merging code nobody named.
	// It is the explicit-head half of the merge endpoints' non-idempotency
	// contract; the API requires it.
	ExpectedHeadOID string
	// Author and Committer are resolved from recorded identities. Merge and
	// squash use both. Rebase keeps each source author and uses Committer.
	// Actor authorizes the merge and supplies the merged-by and audit records.
	Author    platformgit.CommitIdentity
	Committer platformgit.CommitIdentity
	Request   audit.RequestContext
}

func (s *MergeService) Merge(ctx context.Context, input MergeInput) (PullRequest, error) {
	return s.merge(ctx, input, nil)
}

// merge is Merge plus the automation guard: a non-nil key is journaled with
// the attempt and re-validated inside the publication transaction.
func (s *MergeService) merge(ctx context.Context, input MergeInput, scheduled *scheduledMergeKey) (PullRequest, error) {
	base, err := requireMergeWrite(ctx, s.access, input.Actor, input.RepositoryID)
	if err != nil {
		return PullRequest{}, err
	}
	pr, err := s.store.Get(ctx, base.ID, input.Number)
	if err != nil {
		return PullRequest{}, err
	}
	if err := pr.Mergeable(); err != nil {
		return PullRequest{}, err
	}
	if input.ExpectedHeadOID != "" && input.ExpectedHeadOID != pr.ResolvedHeadOID {
		return PullRequest{}, ErrHeadRefMoved
	}
	head, err := requireMergeHeadRead(ctx, s.access, input.Actor, base, pr.HeadRepositoryID)
	if err != nil {
		return PullRequest{}, err
	}
	methods, err := s.store.GetAllowedMergeMethods(ctx, base.ID)
	if err != nil {
		return PullRequest{}, err
	}
	method, err := methods.selectMethod(input.Method)
	if err != nil {
		return PullRequest{}, err
	}
	basePath, err := s.layout.RepositoryPath(base.StorageID)
	if err != nil {
		return PullRequest{}, err
	}
	headPath, err := s.layout.RepositoryPath(head.StorageID)
	if err != nil {
		return PullRequest{}, err
	}
	baseBranch, err := branchName(pr.BaseRef, "")
	if err != nil {
		return PullRequest{}, err
	}
	headBranch, err := branchName(pr.HeadRef, "")
	if err != nil {
		return PullRequest{}, err
	}
	if err := verifyMergeBranch(ctx, s.runner, basePath, baseBranch, pr.ResolvedBaseOID, ErrBaseRefMoved); err != nil {
		return PullRequest{}, err
	}
	if err := verifyMergeBranch(ctx, s.runner, headPath, headBranch, pr.ResolvedHeadOID, ErrHeadRefMoved); err != nil {
		return PullRequest{}, err
	}
	if pr.ResolvedBaseOID == pr.ResolvedHeadOID {
		return PullRequest{}, ErrIdenticalMergeTips
	}
	snapshot, err := s.store.LoadMergeabilitySnapshot(ctx, base.ID, pr.Number)
	if err != nil {
		return PullRequest{}, err
	}
	if err := checkMergeRequirements(pr, snapshot); err != nil {
		return PullRequest{}, err
	}
	mergedAt := time.Now().UTC().Truncate(time.Second)
	actorID, kind, _, _ := audit.Actor(input.Actor.UserID, input.Actor.IsInstanceAdmin, input.Request)
	attempt := MergeAttempt{
		ID: newPullRequestIdentifier(), Method: method, MergedAt: mergedAt,
		ActorID: actorID, ActorKind: kind, Request: input.Request, ScheduledMerge: scheduled,
	}
	// A merge or squash message uses the PR title and repository-local PR
	// number. Squash omits the source commit subjects. Rebase keeps each
	// original message in the replay.
	request := platformgit.MergeCommitRequest{
		RepositoryPath: basePath, HeadRepositoryPath: headPath,
		BaseOID: pr.ResolvedBaseOID, HeadOID: pr.ResolvedHeadOID,
		Author: input.Author, Committer: input.Committer, Time: mergedAt,
		Message: fmt.Sprintf("%s (#%d)\n", pr.Title, pr.Number),
	}
	switch method {
	case MergeMethodCommit:
		attempt.CommitOID, err = s.runner.CreateMergeCommit(ctx, request)
	case MergeMethodSquash:
		attempt.CommitOID, err = s.runner.CreateSquashCommit(ctx, request)
	case MergeMethodRebase:
		attempt.ReplayedCommitOIDs, err = s.runner.CreateRebaseCommits(ctx, request)
		if err == nil {
			if len(attempt.ReplayedCommitOIDs) == 0 {
				return PullRequest{}, ErrNoRebaseCommits
			}
			attempt.CommitOID = attempt.ReplayedCommitOIDs[len(attempt.ReplayedCommitOIDs)-1]
		}
	}
	if err != nil {
		return PullRequest{}, err
	}
	if err := s.store.PrepareMerge(ctx, pr, attempt); err != nil {
		return PullRequest{}, err
	}

	var refusal error
	updated, err := s.store.CompleteMerge(ctx, base.ID, pr.Number, attempt.ID,
		func(access AccessService, locked PullRequest, pending MergeAttempt, snapshot MergeabilitySnapshot, methods AllowedMergeMethods) (bool, error) {
			if access == nil {
				access = s.access
			}
			if _, err := requireMergeWrite(ctx, access, input.Actor, base.ID); err != nil {
				refusal = err
				return false, nil
			}
			if _, err := requireMergeHeadRead(ctx, access, input.Actor, base, locked.HeadRepositoryID); err != nil {
				refusal = err
				return false, nil
			}
			if _, err := methods.selectMethod(pending.Method); err != nil {
				refusal = err
				return false, nil
			}
			if err := checkMergeRequirements(locked, snapshot); err != nil {
				refusal = err
				return false, nil
			}
			err := s.runner.UpdateMergeRef(ctx, platformgit.MergeRefUpdate{
				RepositoryPath: basePath, HeadRepositoryPath: headPath,
				BaseRef: "refs/heads/" + baseBranch, BaseOID: locked.ResolvedBaseOID,
				HeadRef: "refs/heads/" + headBranch, HeadOID: locked.ResolvedHeadOID,
				MergeOID: pending.CommitOID,
			})
			var changed *platformgit.RefChangedError
			if errors.As(err, &changed) {
				refusal = ErrBaseRefMoved
				if changed.Head {
					refusal = ErrHeadRefMoved
				}
				return false, nil
			}
			if err != nil {
				return false, err
			}
			// Keep the journal if publication cannot be confirmed. Reconciliation
			// can distinguish a later push containing the merge from a lost tip.
			if err := verifyMergeBranch(ctx, s.runner, basePath, baseBranch, pending.CommitOID, ErrMergeTargetMismatch); err != nil {
				return false, err
			}
			return true, nil
		})
	if err != nil {
		if errors.Is(err, ErrAlreadyMerged) || errors.Is(err, ErrConflict) ||
			errors.Is(err, errScheduledMergeChanged) {
			// The journal was cleared with the refusal; nothing is pending.
			return PullRequest{}, err
		}
		return PullRequest{}, fmt.Errorf("%w: %w", ErrMergePending, err)
	}
	if refusal != nil {
		return PullRequest{}, refusal
	}
	return updated, nil
}

// ReconcileMerge resolves a pending publication after a crash or an ambiguous
// write error. A caller with write access can retry it for the same PR. The
// journal supplies the final tip, method, original actor, and time. If that
// tip is still reachable from the target, reconciliation records it as merged
// without a Git write. If the target has history and lacks the candidate, the
// attempt is cleared so the PR can be retried. Repair or restore an unreadable
// target before retrying reconciliation.
func (s *MergeService) ReconcileMerge(ctx context.Context, input GetInput) (PullRequest, error) {
	base, err := requireMergeWrite(ctx, s.access, input.Actor, input.RepositoryID)
	if err != nil {
		return PullRequest{}, err
	}
	basePath, err := s.layout.RepositoryPath(base.StorageID)
	if err != nil {
		return PullRequest{}, err
	}
	return s.store.CompleteMerge(ctx, base.ID, input.Number, "",
		func(_ AccessService, pr PullRequest, attempt MergeAttempt, _ MergeabilitySnapshot, _ AllowedMergeMethods) (bool, error) {
			branch, err := branchName(pr.BaseRef, "")
			if err != nil {
				return false, err
			}
			target, err := readBranchOID(ctx, s.runner, basePath, branch)
			if err != nil {
				return false, err
			}
			return s.runner.MergeCommitReachable(ctx, basePath, target, attempt.CommitOID)
		})
}

func requireMergeWrite(ctx context.Context, access AccessService, actor repository.Principal, repoID string) (repository.Repository, error) {
	repo, _, err := requireRepository(ctx, access, actor, repoID, repository.LevelWrite)
	if err != nil {
		return repository.Repository{}, err
	}
	if actor.IsAnonymous() {
		return repository.Repository{}, ErrForbidden
	}
	return repo, nil
}

func requireMergeHeadRead(ctx context.Context, access AccessService, actor repository.Principal, base repository.Repository, headID string) (repository.Repository, error) {
	if base.ID == headID {
		return base, nil
	}
	head, _, err := requireRepository(ctx, access, actor, headID, repository.LevelRead)
	if errors.Is(err, ErrForbidden) {
		return repository.Repository{}, ErrNotFound
	}
	return head, err
}

func verifyMergeBranch(ctx context.Context, runner Runner, path, branch, expected string, moved error) error {
	oid, err := readBranchOID(ctx, runner, path, branch)
	if errors.Is(err, ErrRefNotFound) || (err == nil && oid != expected) {
		return moved
	}
	return err
}

func checkMergeRequirements(pr PullRequest, snapshot MergeabilitySnapshot) error {
	if snapshot.Reviews.HeadOID != pr.ResolvedHeadOID {
		return ErrHeadRefMoved
	}
	// The conflict gate reads the durable computation for this exact pair.
	// A stale or missing result normalizes to unknown and refuses the
	// merge rather than guessing mergeable; the Git merge methods still
	// test conflicts again while building the candidate, which is what
	// catches a rebase replay conflict the merge tree does not see.
	snapshot.BaseOID = pr.ResolvedBaseOID
	snapshot.Conflicts = snapshot.Conflicts.normalized(pr.ResolvedBaseOID, pr.ResolvedHeadOID)
	result := EvaluateMergeability(snapshot)
	if len(result.BlockedChecks) != 0 {
		return &UnsatisfiedCheckRequirementsError{Evaluation: result}
	}
	if !result.Reviews.Satisfied {
		return &UnsatisfiedReviewRequirementError{Evaluation: result.Reviews}
	}
	switch result.ConflictState {
	case ConflictConflicting:
		return &platformgit.MergeConflictError{Paths: result.ConflictingPaths}
	case ConflictMergeable:
		return nil
	default:
		return ErrMergeabilityUnknown
	}
}
