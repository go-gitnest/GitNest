package pullrequest

import (
	"context"
	"errors"
	"slices"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

var (
	ErrInvalidMinimumApprovals = errors.New("the minimum number of approvals must be nonnegative")
	ErrInvalidRequiredReviewer = errors.New("required reviewers must be existing user accounts")
	errReviewRequirementStore  = errors.New("pull-request review requirement store is not configured")
)

const actionReviewRequirementUpdated = "repo.review_requirements_updated"

type RequiredReviewer struct {
	UserID   string
	Username string
}

// ReviewRequirement is the current repository-wide policy. A repository with
// no configured policy uses the zero value.
type ReviewRequirement struct {
	MinimumApprovals int64
	// AuthorCounts gives a known author one implicit credit toward the minimum
	// and fulfills their own slot if they are on the required list. When false,
	// the author receives no credit and their own slot is excluded for this PR.
	// A review submitted by the author never supplies approval credit.
	AuthorCounts          bool
	DismissStaleApprovals bool // Dismissal on push is handled separately from evaluation.
	RequiredReviewers     []RequiredReviewer
}

type SetReviewRequirementInput struct {
	Actor                 repository.Principal
	RepositoryID          string
	MinimumApprovals      int64
	AuthorCounts          bool
	DismissStaleApprovals bool
	RequiredReviewerIDs   []string
	Request               audit.RequestContext
}

type StoreSetReviewRequirement struct {
	RepositoryID          string
	MinimumApprovals      int64
	AuthorCounts          bool
	DismissStaleApprovals bool
	RequiredReviewerIDs   []string
	Event                 audit.Event
}

// ReviewRequirementSnapshot contains the policy, head and review history from
// one storage snapshot. Reviews have the same order as ReviewStore.ListReviews.
type ReviewRequirementSnapshot struct {
	HeadOID     string
	AuthorID    string
	Requirement ReviewRequirement
	Reviews     []Review
}

// ReviewRequirementStore persists repository policy and reads evaluation inputs.
// A policy write replaces the entire policy and records its audit event atomically.
type ReviewRequirementStore interface {
	GetReviewRequirement(context.Context, string) (ReviewRequirement, error)
	SetReviewRequirement(context.Context, StoreSetReviewRequirement) (ReviewRequirement, error)
	LoadReviewRequirementSnapshot(context.Context, string, int64) (ReviewRequirementSnapshot, error)
}

// ReviewRequirementEvaluation explains every unmet review condition at HeadOID.
type ReviewRequirementEvaluation struct {
	HeadOID              string
	Satisfied            bool
	ApprovalCount        int64 // Distinct reviewers with current-head approvals.
	AuthorCredited       bool  // One additional credit from the repository policy.
	MissingApprovals     int64
	MissingReviewers     []RequiredReviewer
	ChangesRequestedBy   []string                   // User IDs with an outstanding change request.
	StaleApprovalsBy     []string                   // User IDs whose latest approval is for a different head and was retained.
	DismissedApprovalsBy map[string]ReviewDismissal // Latest decisions dismissed by the policy, keyed by user ID.
}

func (s *LifecycleService) GetReviewRequirement(ctx context.Context, actor repository.Principal, repositoryID string) (ReviewRequirement, error) {
	repo, _, err := s.require(ctx, actor, repositoryID, repository.LevelRead)
	if err != nil {
		return ReviewRequirement{}, err
	}
	store, ok := s.store.(ReviewRequirementStore)
	if !ok {
		return ReviewRequirement{}, errReviewRequirementStore
	}
	return store.GetReviewRequirement(ctx, repo.ID)
}

// SetReviewRequirement replaces a repository's policy without editing reviews.
func (s *LifecycleService) SetReviewRequirement(ctx context.Context, input SetReviewRequirementInput) (ReviewRequirement, error) {
	repo, _, err := s.require(ctx, input.Actor, input.RepositoryID, repository.LevelAdmin)
	if err != nil {
		return ReviewRequirement{}, err
	}
	if input.MinimumApprovals < 0 {
		return ReviewRequirement{}, ErrInvalidMinimumApprovals
	}
	reviewerIDs := make([]string, 0, len(input.RequiredReviewerIDs))
	for _, rawID := range input.RequiredReviewerIDs {
		id, err := uuid.Parse(rawID)
		if err != nil || id == uuid.Nil {
			return ReviewRequirement{}, ErrInvalidRequiredReviewer
		}
		reviewerIDs = append(reviewerIDs, id.String())
	}
	slices.Sort(reviewerIDs)
	reviewerIDs = slices.Compact(reviewerIDs)
	store, ok := s.store.(ReviewRequirementStore)
	if !ok {
		return ReviewRequirement{}, errReviewRequirementStore
	}
	actorID, kind, address, agent := audit.Actor(input.Actor.UserID, input.Actor.IsInstanceAdmin, input.Request)
	return store.SetReviewRequirement(ctx, StoreSetReviewRequirement{
		RepositoryID: repo.ID, MinimumApprovals: input.MinimumApprovals, AuthorCounts: input.AuthorCounts,
		DismissStaleApprovals: input.DismissStaleApprovals, RequiredReviewerIDs: reviewerIDs,
		Event: audit.Event{
			Action: actionReviewRequirementUpdated, ActorID: actorID, ActorKind: kind,
			ScopeType: audit.ScopeRepository, ScopeID: repo.ID,
			SubjectType: audit.SubjectRepository, SubjectID: repo.ID,
			SourceAddress: address, UserAgent: agent,
			Detail: map[string]any{
				"minimum_approvals": input.MinimumApprovals, "author_counts": input.AuthorCounts,
				"dismiss_stale_approvals": input.DismissStaleApprovals, "required_reviewer_ids": reviewerIDs,
			},
		},
	})
}

// EvaluateReviewRequirement evaluates the stored review policy for a pull request
// the caller can read. The result applies to the head identified in the result.
func (s *LifecycleService) EvaluateReviewRequirement(ctx context.Context, input GetInput) (ReviewRequirementEvaluation, error) {
	repo, _, err := s.require(ctx, input.Actor, input.RepositoryID, repository.LevelRead)
	if err != nil {
		return ReviewRequirementEvaluation{}, err
	}
	store, ok := s.store.(ReviewRequirementStore)
	if !ok {
		return ReviewRequirementEvaluation{}, errReviewRequirementStore
	}
	snapshot, err := store.LoadReviewRequirementSnapshot(ctx, repo.ID, input.Number)
	if err != nil {
		return ReviewRequirementEvaluation{}, err
	}
	return evaluateReviewRequirement(snapshot), nil
}

func evaluateReviewRequirement(snapshot ReviewRequirementSnapshot) ReviewRequirementEvaluation {
	requirement := snapshot.Requirement
	result := ReviewRequirementEvaluation{
		HeadOID: snapshot.HeadOID, AuthorCredited: requirement.AuthorCounts && snapshot.AuthorID != "",
	}
	current := summarizeReviews(snapshot.Reviews).CurrentByReviewer
	for reviewerID, review := range current {
		if reviewerID == snapshot.AuthorID {
			continue
		}
		if review.Dismissal != nil {
			if result.DismissedApprovalsBy == nil {
				result.DismissedApprovalsBy = make(map[string]ReviewDismissal)
			}
			result.DismissedApprovalsBy[reviewerID] = *review.Dismissal
			continue
		}
		switch review.State {
		case ReviewStateApproved:
			if review.HeadOID == snapshot.HeadOID {
				result.ApprovalCount++
			} else {
				result.StaleApprovalsBy = append(result.StaleApprovalsBy, reviewerID)
			}
		case ReviewStateChangesRequested:
			// A push does not clear an outstanding request for changes.
			result.ChangesRequestedBy = append(result.ChangesRequestedBy, reviewerID)
		}
	}
	for _, reviewer := range requirement.RequiredReviewers {
		if reviewer.UserID == snapshot.AuthorID {
			continue
		}
		review := current[reviewer.UserID]
		if review.State != ReviewStateApproved || review.HeadOID != snapshot.HeadOID || review.Dismissal != nil {
			result.MissingReviewers = append(result.MissingReviewers, reviewer)
		}
	}
	credits := result.ApprovalCount
	if result.AuthorCredited {
		credits++
	}
	result.MissingApprovals = max(0, requirement.MinimumApprovals-credits)
	result.Satisfied = result.MissingApprovals == 0 && len(result.MissingReviewers) == 0 && len(result.ChangesRequestedBy) == 0
	slices.Sort(result.ChangesRequestedBy)
	slices.Sort(result.StaleApprovalsBy)
	return result
}
