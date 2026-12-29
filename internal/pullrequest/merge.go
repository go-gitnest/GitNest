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

const MergeMethodCommit MergeMethod = "merge"

var (
	ErrUnsupportedMergeMethod = errors.New("only merge commits are enabled")
	ErrAlreadyMerged          = errors.New("the pull request is already merged")
	ErrBaseRefMoved           = errors.New("the pull-request base branch moved")
	ErrHeadRefMoved           = errors.New("the pull-request head branch moved")
	ErrIdenticalMergeTips     = errors.New("the pull-request branches point to the same commit")
	ErrMergeConflict          = platformgit.ErrMergeConflict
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
	ID        string               `json:"id"`
	CommitOID string               `json:"commit_oid"`
	MergedAt  time.Time            `json:"merged_at"`
	ActorID   string               `json:"actor_id"`
	ActorKind audit.ActorKind      `json:"actor_kind"`
	Request   audit.RequestContext `json:"request"`
}

// MergeStore journals the candidate before publication. CompleteMerge holds
// the PR stable while publish runs. A true result records the merge and its
// audit event. A false result with no error clears the attempt. An error
// retains it. An empty attempt ID reconciles the pending attempt.
type MergeStore interface {
	Get(context.Context, string, int64) (PullRequest, error)
	LoadReviewRequirementSnapshot(context.Context, string, int64) (ReviewRequirementSnapshot, error)
	PrepareMerge(ctx context.Context, pr PullRequest, attempt MergeAttempt) error
	CompleteMerge(ctx context.Context, repositoryID string, number int64, attemptID string, publish MergePublication) (PullRequest, error)
}

// MergePublication uses the store's transaction-bound access service when
// supplied, so the final permission check shares the publication transaction.
type MergePublication func(AccessService, PullRequest, MergeAttempt, ReviewRequirementSnapshot) (bool, error)

type MergeRunner interface {
	Runner
	CreateMergeCommit(context.Context, platformgit.MergeCommitRequest) (string, error)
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
	// Author and Committer are resolved by the application from recorded
	// identities. Actor independently identifies the account authorizing
	// the merge and is the source of the merged-by and audit records.
	Author    platformgit.CommitIdentity
	Committer platformgit.CommitIdentity
	Request   audit.RequestContext
}

func (s *MergeService) Merge(ctx context.Context, input MergeInput) (PullRequest, error) {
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
	if input.Method != "" && input.Method != MergeMethodCommit {
		return PullRequest{}, ErrUnsupportedMergeMethod
	}
	head, err := requireMergeHeadRead(ctx, s.access, input.Actor, base, pr.HeadRepositoryID)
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
	snapshot, err := s.store.LoadReviewRequirementSnapshot(ctx, base.ID, pr.Number)
	if err != nil {
		return PullRequest{}, err
	}
	if err := checkMergeReviews(pr, snapshot); err != nil {
		return PullRequest{}, err
	}
	mergedAt := time.Now().UTC().Truncate(time.Second)
	commitOID, err := s.runner.CreateMergeCommit(ctx, platformgit.MergeCommitRequest{
		RepositoryPath: basePath, HeadRepositoryPath: headPath,
		BaseOID: pr.ResolvedBaseOID, HeadOID: pr.ResolvedHeadOID,
		Author: input.Author, Committer: input.Committer, Time: mergedAt,
		Message: fmt.Sprintf("%s (#%d)\n", pr.Title, pr.Number),
	})
	if err != nil {
		return PullRequest{}, err
	}
	actorID, kind, _, _ := audit.Actor(input.Actor.UserID, input.Actor.IsInstanceAdmin, input.Request)
	attempt := MergeAttempt{
		ID: newPullRequestIdentifier(), CommitOID: commitOID, MergedAt: mergedAt,
		ActorID: actorID, ActorKind: kind, Request: input.Request,
	}
	if err := s.store.PrepareMerge(ctx, pr, attempt); err != nil {
		return PullRequest{}, err
	}

	var refusal error
	updated, err := s.store.CompleteMerge(ctx, base.ID, pr.Number, attempt.ID,
		func(access AccessService, locked PullRequest, pending MergeAttempt, snapshot ReviewRequirementSnapshot) (bool, error) {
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
			if err := checkMergeReviews(locked, snapshot); err != nil {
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
			return err == nil, err
		})
	if err != nil {
		if errors.Is(err, ErrAlreadyMerged) || errors.Is(err, ErrConflict) {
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
// journal supplies the exact commit, original actor, and time. If that commit
// is still reachable from the target, reconciliation records it as merged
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
		func(_ AccessService, pr PullRequest, attempt MergeAttempt, _ ReviewRequirementSnapshot) (bool, error) {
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

func checkMergeReviews(pr PullRequest, snapshot ReviewRequirementSnapshot) error {
	if snapshot.HeadOID != pr.ResolvedHeadOID {
		return ErrHeadRefMoved
	}
	result := evaluateReviewRequirement(snapshot)
	if !result.Satisfied {
		return &UnsatisfiedReviewRequirementError{Evaluation: result}
	}
	return nil
}
