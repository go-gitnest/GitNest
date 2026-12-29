package pullrequest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type ReviewState string

const (
	ReviewStateComment          ReviewState = "comment"
	ReviewStateApproved         ReviewState = "approved"
	ReviewStateChangesRequested ReviewState = "changes_requested"
)

const ReviewDismissalHeadChanged = "head_changed"

// ReviewDismissal records when the policy invalidated an approval after a push.
type ReviewDismissal struct {
	Reason     string
	ActorKind  audit.ActorKind
	At         time.Time
	OldHeadOID string
	NewHeadOID string
	// ActorID is the account that initiated the comparison update, when known.
	// The actor kind is retained if that account is later deleted.
	ActorID string
}

func (d ReviewDismissal) Explanation() string {
	return fmt.Sprintf("Approval dismissed because the head changed from %s to %s", d.OldHeadOID, d.NewHeadOID)
}

type ReviewAggregateState string

const (
	ReviewAggregateApproved         ReviewAggregateState = "approved"
	ReviewAggregateChangesRequested ReviewAggregateState = "changes_requested"
	ReviewAggregateRequired         ReviewAggregateState = "review_required"
)

var (
	ErrAnonymousReviewer    = errors.New("submitting a review requires a signed-in account")
	ErrInvalidReviewState   = errors.New("the review state must be comment, approved, or changes_requested")
	ErrInvalidReviewBody    = errors.New("the review body must be valid UTF-8 text without NUL and at most 65536 characters")
	ErrSelfReviewDecision   = errors.New("the pull-request author cannot approve or request changes")
	ErrClosedReviewDecision = errors.New("a closed pull request cannot be approved or have changes requested")
	errReviewStore          = errors.New("pull-request review store is not configured")
)

// Review records a submission against the pull request's head at that time.
// State is the submitted decision. Dismissal records when it was invalidated.
type Review struct {
	ID            string
	PullRequestID string
	ReviewerID    string // Empty when the reviewing account has been deleted.
	State         ReviewState
	Body          string
	HeadOID       string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	Dismissal     *ReviewDismissal
}

// ReviewSummary projects history and the latest decision from each reviewer.
type ReviewSummary struct {
	Reviews           []Review
	CurrentByReviewer map[string]Review
	AggregateState    ReviewAggregateState
	// ReRequestReviewerIDs carries re-request intent for reviewers whose latest decision was dismissed.
	ReRequestReviewerIDs []string
}

type SubmitReviewInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	State        ReviewState
	Body         string
	Request      audit.RequestContext
}

type StoreCreateReview struct {
	Review          Review
	ExpectedVersion int
	Event           audit.Event
}

// ReviewStore is the lifecycle store's review contract. CreateReview checks the
// pull request's version and records the review and event in one transaction.
type ReviewStore interface {
	CreateReview(context.Context, StoreCreateReview) (Review, error)
	// ListReviews returns newest first, with descending ID breaking ties.
	ListReviews(context.Context, string) ([]Review, error)
}

// SubmitReview records a signed-in reader's review against the current head.
func (s *LifecycleService) SubmitReview(ctx context.Context, input SubmitReviewInput) (Review, error) {
	pr, err := s.Get(ctx, GetInput{Actor: input.Actor, RepositoryID: input.RepositoryID, Number: input.Number})
	if err != nil {
		return Review{}, err
	}
	if input.Actor.IsAnonymous() {
		return Review{}, ErrAnonymousReviewer
	}
	switch input.State {
	case ReviewStateComment:
		// Comments remain available after closure so discussion can continue.
	case ReviewStateApproved, ReviewStateChangesRequested:
		if input.Actor.UserID == pr.AuthorID {
			return Review{}, ErrSelfReviewDecision
		}
		if !pr.IsOpen() {
			return Review{}, ErrClosedReviewDecision
		}
	default:
		return Review{}, ErrInvalidReviewState
	}
	// The general body is optional for every review state.
	if !utf8.ValidString(input.Body) || strings.IndexByte(input.Body, 0) >= 0 || utf8.RuneCountInString(input.Body) > MaxBodyLength {
		return Review{}, ErrInvalidReviewBody
	}
	store, ok := s.store.(ReviewStore)
	if !ok {
		return Review{}, errReviewStore
	}
	review := Review{
		ID: newPullRequestIdentifier(), PullRequestID: pr.ID, ReviewerID: input.Actor.UserID,
		State: input.State, Body: input.Body, HeadOID: pr.ResolvedHeadOID,
	}
	event := s.event(input.Actor, audit.ActionPullRequestReviewSubmitted, input.Request, pr.ID)
	event.SubjectType, event.SubjectID = audit.SubjectReview, review.ID
	event.Detail = map[string]any{
		"repository_id": pr.RepositoryID, "number": pr.Number, "state": string(review.State),
		"base_oid": pr.ResolvedBaseOID, "head_oid": review.HeadOID,
	}
	return store.CreateReview(ctx, StoreCreateReview{Review: review, ExpectedVersion: pr.Version, Event: event})
}

// ListReviews loads the review history and derives the current decisions for
// the same readers who can see the pull request.
func (s *LifecycleService) ListReviews(ctx context.Context, input GetInput) (ReviewSummary, error) {
	pr, err := s.Get(ctx, input)
	if err != nil {
		return ReviewSummary{}, err
	}
	store, ok := s.store.(ReviewStore)
	if !ok {
		return ReviewSummary{}, errReviewStore
	}
	reviews, err := store.ListReviews(ctx, pr.ID)
	if err != nil {
		return ReviewSummary{}, err
	}
	return summarizeReviews(reviews), nil
}

// The history is newest first. A dismissed decision still supersedes an
// earlier decision by the same reviewer, but contributes no approval.
func summarizeReviews(reviews []Review) ReviewSummary {
	summary := ReviewSummary{
		Reviews: reviews, CurrentByReviewer: make(map[string]Review), AggregateState: ReviewAggregateRequired,
	}
	for _, review := range reviews {
		if review.State == ReviewStateComment || review.ReviewerID == "" {
			continue
		}
		if _, exists := summary.CurrentByReviewer[review.ReviewerID]; exists {
			continue
		}
		summary.CurrentByReviewer[review.ReviewerID] = review
		if review.Dismissal != nil {
			summary.ReRequestReviewerIDs = append(summary.ReRequestReviewerIDs, review.ReviewerID)
			continue
		}
		switch review.State {
		case ReviewStateChangesRequested:
			summary.AggregateState = ReviewAggregateChangesRequested
		case ReviewStateApproved:
			if summary.AggregateState == ReviewAggregateRequired {
				summary.AggregateState = ReviewAggregateApproved
			}
		}
	}
	slices.Sort(summary.ReRequestReviewerIDs)
	return summary
}
