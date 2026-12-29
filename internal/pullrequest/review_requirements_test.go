package pullrequest

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type reviewRequirementStoreFake struct {
	*reviewStoreFake
	requirement ReviewRequirement
	lastUpdate  *StoreSetReviewRequirement
	reads       int
}

func (f *reviewRequirementStoreFake) GetReviewRequirement(context.Context, string) (ReviewRequirement, error) {
	f.reads++
	return f.requirement, nil
}

func (f *reviewRequirementStoreFake) SetReviewRequirement(_ context.Context, input StoreSetReviewRequirement) (ReviewRequirement, error) {
	f.lastUpdate = &input
	f.requirement = ReviewRequirement{
		MinimumApprovals: input.MinimumApprovals, AuthorCounts: input.AuthorCounts, DismissStaleApprovals: input.DismissStaleApprovals,
	}
	for _, id := range input.RequiredReviewerIDs {
		f.requirement.RequiredReviewers = append(f.requirement.RequiredReviewers, RequiredReviewer{UserID: id})
	}
	return f.requirement, nil
}

func (f *reviewRequirementStoreFake) LoadReviewRequirementSnapshot(ctx context.Context, repoID string, number int64) (ReviewRequirementSnapshot, error) {
	f.reads++
	pr, err := f.Get(ctx, repoID, number)
	if err != nil {
		return ReviewRequirementSnapshot{}, err
	}
	return ReviewRequirementSnapshot{
		HeadOID: pr.ResolvedHeadOID, AuthorID: pr.AuthorID, Requirement: f.requirement, Reviews: f.reviews,
	}, nil
}

func newReviewRequirementFixture(level repository.Level) (*LifecycleService, *reviewRequirementStoreFake) {
	service, reviews := newReviewFixture(level, "author", StateOpen)
	store := &reviewRequirementStoreFake{reviewStoreFake: reviews}
	service.store = store
	return service, store
}

func TestReviewRequirementAuthorization(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name          string
		actor         repository.Principal
		level         repository.Level
		wantSet       error
		wantRead      error
		wantReadCalls int
	}{
		{"admin", repository.User("admin", false), repository.LevelAdmin, nil, nil, 2},
		{"writer", repository.User("writer", false), repository.LevelWrite, ErrForbidden, nil, 2},
		{"no access", repository.User("outsider", false), repository.LevelNone, ErrNotFound, ErrNotFound, 0},
		{"anonymous", repository.Anonymous(), repository.LevelNone, ErrNotFound, ErrNotFound, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, store := newReviewRequirementFixture(test.level)
			written, err := service.SetReviewRequirement(ctx, SetReviewRequirementInput{
				Actor: test.actor, RepositoryID: testRepoID, MinimumApprovals: 2, DismissStaleApprovals: true,
			})
			if !errors.Is(err, test.wantSet) || (store.lastUpdate == nil) != (test.wantSet != nil) {
				t.Fatalf("set requirement = %+v, %v, store input = %+v, want %v", written, err, store.lastUpdate, test.wantSet)
			}
			got, err := service.GetReviewRequirement(ctx, test.actor, testRepoID)
			if !errors.Is(err, test.wantRead) || !reflect.DeepEqual(got, written) {
				t.Fatalf("get requirement = %+v, %v, want %+v, %v", got, err, written, test.wantRead)
			}
			evaluation, err := service.EvaluateReviewRequirement(ctx, GetInput{Actor: test.actor, RepositoryID: testRepoID, Number: 7})
			if !errors.Is(err, test.wantRead) || store.reads != test.wantReadCalls {
				t.Fatalf("evaluate requirement = %+v, %v, store reads = %d, want %v and %d reads",
					evaluation, err, store.reads, test.wantRead, test.wantReadCalls)
			}
			if test.wantRead != nil && !reflect.DeepEqual(evaluation, ReviewRequirementEvaluation{}) {
				t.Fatalf("denied evaluation returned %+v", evaluation)
			}
		})
	}
}

func TestReviewRequirementEvaluation(t *testing.T) {
	ctx := context.Background()
	const head = "head-oid"
	first := RequiredReviewer{UserID: "reviewer-a", Username: "alice"}
	second := RequiredReviewer{UserID: "reviewer-b", Username: "bob"}
	author := RequiredReviewer{UserID: "author", Username: "pr-author"}
	approval := Review{ReviewerID: first.UserID, HeadOID: head, State: ReviewStateApproved}
	secondApproval := Review{ReviewerID: second.UserID, HeadOID: head, State: ReviewStateApproved}
	staleApproval := Review{ReviewerID: first.UserID, HeadOID: "previous-head", State: ReviewStateApproved}
	selfApproval := Review{ReviewerID: author.UserID, HeadOID: head, State: ReviewStateApproved}
	changes := Review{ReviewerID: second.UserID, HeadOID: head, State: ReviewStateChangesRequested}
	dismissal := ReviewDismissal{Reason: ReviewDismissalHeadChanged, OldHeadOID: head, NewHeadOID: "new-head", ActorKind: audit.ActorSystem}
	dismissed := approval
	dismissed.Dismissal = &dismissal
	for _, test := range []struct {
		name        string
		requirement ReviewRequirement
		reviews     []Review
		want        ReviewRequirementEvaluation
	}{
		{
			name: "default policy",
			want: ReviewRequirementEvaluation{Satisfied: true},
		},
		{
			name:        "enough approvals and a comment leaves the decision intact",
			requirement: ReviewRequirement{MinimumApprovals: 2, RequiredReviewers: []RequiredReviewer{first}},
			reviews:     []Review{{ReviewerID: first.UserID, HeadOID: head, State: ReviewStateComment}, secondApproval, approval},
			want:        ReviewRequirementEvaluation{Satisfied: true, ApprovalCount: 2},
		},
		{
			name:        "missing approvals count distinct reviewers",
			requirement: ReviewRequirement{MinimumApprovals: 3},
			reviews:     []Review{approval, approval, {HeadOID: head, State: ReviewStateApproved}},
			want:        ReviewRequirementEvaluation{ApprovalCount: 1, MissingApprovals: 2},
		},
		{
			name:        "missing required reviewer is named even when the minimum is met",
			requirement: ReviewRequirement{MinimumApprovals: 1, RequiredReviewers: []RequiredReviewer{second}},
			reviews:     []Review{approval},
			want:        ReviewRequirementEvaluation{ApprovalCount: 1, MissingReviewers: []RequiredReviewer{second}},
		},
		{
			name:        "changes requested supersedes approval and blocks",
			requirement: ReviewRequirement{MinimumApprovals: 1},
			reviews:     []Review{changes, secondApproval, approval},
			want:        ReviewRequirementEvaluation{ApprovalCount: 1, ChangesRequestedBy: []string{second.UserID}},
		},
		{
			name:        "changes requested survives a new head until the reviewer approves",
			requirement: ReviewRequirement{MinimumApprovals: 1},
			reviews:     []Review{approval, {ReviewerID: second.UserID, HeadOID: "previous-head", State: ReviewStateChangesRequested}},
			want:        ReviewRequirementEvaluation{ApprovalCount: 1, ChangesRequestedBy: []string{second.UserID}},
		},
		{
			name:        "approval supersedes changes requested",
			requirement: ReviewRequirement{MinimumApprovals: 1},
			reviews:     []Review{secondApproval, changes},
			want:        ReviewRequirementEvaluation{Satisfied: true, ApprovalCount: 1},
		},
		{
			name:        "stale approval is explained with dismissal disabled",
			requirement: ReviewRequirement{MinimumApprovals: 1, RequiredReviewers: []RequiredReviewer{first}},
			reviews:     []Review{staleApproval},
			want: ReviewRequirementEvaluation{
				MissingApprovals: 1, MissingReviewers: []RequiredReviewer{first}, StaleApprovalsBy: []string{first.UserID},
			},
		},
		{
			name:        "stale approval is explained with dismissal enabled",
			requirement: ReviewRequirement{MinimumApprovals: 1, DismissStaleApprovals: true},
			reviews:     []Review{staleApproval},
			want:        ReviewRequirementEvaluation{MissingApprovals: 1, StaleApprovalsBy: []string{first.UserID}},
		},
		{
			name:        "dismissed approval stays dismissed when its head is restored",
			requirement: ReviewRequirement{MinimumApprovals: 1, RequiredReviewers: []RequiredReviewer{first}},
			reviews:     []Review{dismissed, approval},
			want: ReviewRequirementEvaluation{
				MissingApprovals: 1, MissingReviewers: []RequiredReviewer{first},
				DismissedApprovalsBy: map[string]ReviewDismissal{first.UserID: dismissal},
			},
		},
		{
			name:        "a new approval supersedes a dismissed decision",
			requirement: ReviewRequirement{MinimumApprovals: 1, RequiredReviewers: []RequiredReviewer{first}},
			reviews:     []Review{approval, dismissed},
			want:        ReviewRequirementEvaluation{Satisfied: true, ApprovalCount: 1},
		},
		{
			name:        "author is excluded from the reviewer list and the count by default",
			requirement: ReviewRequirement{MinimumApprovals: 2, RequiredReviewers: []RequiredReviewer{author, first}},
			reviews:     []Review{selfApproval, approval},
			want:        ReviewRequirementEvaluation{ApprovalCount: 1, MissingApprovals: 1},
		},
		{
			name:        "author credit fulfills their slot and supplies one minimum credit",
			requirement: ReviewRequirement{MinimumApprovals: 2, AuthorCounts: true, RequiredReviewers: []RequiredReviewer{author, first}},
			reviews:     []Review{approval},
			want:        ReviewRequirementEvaluation{Satisfied: true, ApprovalCount: 1, AuthorCredited: true},
		},
		{
			name:        "author gets one credit even off the list and a self-approval adds nothing",
			requirement: ReviewRequirement{MinimumApprovals: 2, AuthorCounts: true},
			reviews:     []Review{selfApproval},
			want:        ReviewRequirementEvaluation{AuthorCredited: true, MissingApprovals: 1},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, store := newReviewRequirementFixture(repository.LevelRead)
			store.requirement, store.reviews = test.requirement, test.reviews
			got, err := service.EvaluateReviewRequirement(ctx, GetInput{
				Actor: repository.User("reader", false), RepositoryID: testRepoID, Number: 7,
			})
			want := test.want
			want.HeadOID = head
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("evaluation = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

func TestReviewRequirementUpdateReevaluatesExistingReviews(t *testing.T) {
	ctx := context.Background()
	service, store := newReviewRequirementFixture(repository.LevelAdmin)
	const reviewerID = "12345678-abcd-1234-1234-123456789abc"
	actor := repository.User(reviewerID, false)
	review, err := service.SubmitReview(ctx, SubmitReviewInput{
		Actor: actor, RepositoryID: testRepoID, Number: 7, State: ReviewStateApproved,
	})
	if err != nil {
		t.Fatal(err)
	}
	input := SetReviewRequirementInput{
		Actor: actor, RepositoryID: testRepoID, MinimumApprovals: 1,
		RequiredReviewerIDs: []string{reviewerID, strings.ToUpper(reviewerID)},
	}
	if _, err := service.SetReviewRequirement(ctx, input); err != nil {
		t.Fatal(err)
	}
	update := store.lastUpdate
	if update.RepositoryID != testRepoID || !slices.Equal(update.RequiredReviewerIDs, []string{reviewerID}) ||
		update.Event.ScopeType != audit.ScopeRepository || update.Event.ScopeID != testRepoID ||
		update.Event.Action != actionReviewRequirementUpdated || update.Event.ActorID != actor.UserID {
		t.Fatalf("stored update = %+v", update)
	}
	read := GetInput{Actor: actor, RepositoryID: testRepoID, Number: 7}
	if got, err := service.EvaluateReviewRequirement(ctx, read); err != nil || !got.Satisfied {
		t.Fatalf("initial evaluation = %+v, %v", got, err)
	}
	input.MinimumApprovals = 2
	if _, err := service.SetReviewRequirement(ctx, input); err != nil {
		t.Fatal(err)
	}
	if got, err := service.EvaluateReviewRequirement(ctx, read); err != nil || got.Satisfied || got.MissingApprovals != 1 {
		t.Fatalf("evaluation after policy change = %+v, %v", got, err)
	}
	if !slices.Equal(store.reviews, []Review{review}) {
		t.Fatalf("policy update modified reviews: %+v", store.reviews)
	}
}
