package pullrequest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type reviewStoreFake struct {
	*lifecycleStoreFake
	reviews  []Review
	created  *StoreCreateReview
	listedPR string
}

func (f *reviewStoreFake) CreateReview(_ context.Context, input StoreCreateReview) (Review, error) {
	f.created = &input
	f.reviews = append([]Review{input.Review}, f.reviews...)
	return input.Review, nil
}

func (f *reviewStoreFake) ListReviews(_ context.Context, prID string) ([]Review, error) {
	f.listedPR = prID
	return append([]Review(nil), f.reviews...), nil
}

func newReviewFixture(level repository.Level, author string, state State) (*LifecycleService, *reviewStoreFake) {
	store := &reviewStoreFake{lifecycleStoreFake: newLifecycleStoreFake()}
	store.rows[7] = PullRequest{
		ID: "pr-id", RepositoryID: testRepoID, Number: 7, AuthorID: author,
		ResolvedBaseOID: "base-oid", ResolvedHeadOID: "head-oid", State: state, Version: 3,
	}
	access := &lifecycleAccessFake{levels: map[string]repository.Level{testRepoID: level}}
	return NewLifecycleService(access, store, nil), store
}

func TestReviewSubmissionRequiresReadAccess(t *testing.T) {
	for _, test := range []struct {
		name   string
		level  repository.Level
		number int64
	}{
		{name: "no read access", level: repository.LevelNone, number: 7},
		{name: "missing pull request", level: repository.LevelRead, number: 8},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, store := newReviewFixture(test.level, "author", StateOpen)
			ctx := context.Background()
			actor := repository.User("reviewer", false)
			_, err := service.SubmitReview(ctx, SubmitReviewInput{
				Actor: actor, RepositoryID: testRepoID, Number: test.number, State: ReviewStateApproved,
			})
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("submit review = %v, want not found", err)
			}
			_, err = service.ListReviews(ctx, GetInput{Actor: actor, RepositoryID: testRepoID, Number: test.number})
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("list reviews = %v, want not found", err)
			}
			if store.created != nil || store.listedPR != "" {
				t.Fatal("denied request reached the review store")
			}
		})
	}
}

func TestAnonymousReaderCanListButCannotSubmitReviews(t *testing.T) {
	service, store := newReviewFixture(repository.LevelRead, "author", StateOpen)
	ctx := context.Background()
	actor := repository.Anonymous()
	if _, err := service.ListReviews(ctx, GetInput{Actor: actor, RepositoryID: testRepoID, Number: 7}); err != nil {
		t.Fatalf("list public reviews = %v", err)
	}
	_, err := service.SubmitReview(ctx, SubmitReviewInput{
		Actor: actor, RepositoryID: testRepoID, Number: 7, State: ReviewStateComment,
	})
	if !errors.Is(err, ErrAnonymousReviewer) || store.created != nil {
		t.Fatalf("anonymous submission = %v, stored = %+v", err, store.created)
	}
}

func TestReviewSelfDecisionIsRejectedButSelfCommentIsAllowed(t *testing.T) {
	service, store := newReviewFixture(repository.LevelRead, "author", StateOpen)
	ctx := context.Background()
	actor := repository.User("author", false)
	for _, state := range []ReviewState{ReviewStateApproved, ReviewStateChangesRequested} {
		_, err := service.SubmitReview(ctx, SubmitReviewInput{
			Actor: actor, RepositoryID: testRepoID, Number: 7, State: state,
		})
		if !errors.Is(err, ErrSelfReviewDecision) || store.created != nil {
			t.Fatalf("self review (%s) = %v, stored = %+v", state, err, store.created)
		}
	}
	comment, err := service.SubmitReview(ctx, SubmitReviewInput{
		Actor: actor, RepositoryID: testRepoID, Number: 7, State: ReviewStateComment, Body: "note",
	})
	if err != nil {
		t.Fatal(err)
	}
	if comment.HeadOID != "head-oid" || comment.State != ReviewStateComment || comment.Body != "note" ||
		store.created == nil || store.created.ExpectedVersion != 3 {
		t.Fatalf("comment = %+v, stored = %+v", comment, store.created)
	}
	event := store.created.Event
	if event.Action != audit.ActionPullRequestReviewSubmitted || event.ActorID != actor.UserID ||
		event.ScopeType != audit.ScopePullRequest || event.ScopeID != comment.PullRequestID ||
		event.SubjectType != audit.SubjectReview || event.SubjectID != comment.ID ||
		event.Detail["head_oid"] != comment.HeadOID || event.Detail["state"] != string(comment.State) {
		t.Fatalf("review event = %+v", event)
	}
	if _, hasBody := event.Detail["body"]; hasBody {
		t.Fatal("review body was included in the audit event")
	}
}

func TestReviewClosedDecisionRejectedAndCommentAllowed(t *testing.T) {
	service, _ := newReviewFixture(repository.LevelRead, "author", StateClosed)
	_, err := service.SubmitReview(context.Background(), SubmitReviewInput{
		Actor: repository.User("reviewer", false), RepositoryID: testRepoID, Number: 7,
		State: ReviewStateChangesRequested,
	})
	if !errors.Is(err, ErrClosedReviewDecision) {
		t.Fatalf("closed request changes = %v", err)
	}
	if _, err := service.SubmitReview(context.Background(), SubmitReviewInput{
		Actor: repository.User("reviewer", false), RepositoryID: testRepoID, Number: 7,
		State: ReviewStateComment,
	}); err != nil {
		t.Fatalf("closed comment = %v", err)
	}
}

func TestReviewSubmissionValidatesStateAndBody(t *testing.T) {
	service, store := newReviewFixture(repository.LevelRead, "author", StateOpen)
	input := SubmitReviewInput{
		Actor: repository.User("reviewer", false), RepositoryID: testRepoID, Number: 7,
	}
	if _, err := service.SubmitReview(context.Background(), input); !errors.Is(err, ErrInvalidReviewState) {
		t.Fatalf("submit missing state = %v, want invalid review state", err)
	}
	input.State = ReviewStateApproved
	for _, body := range []string{"\xff", "\x00", strings.Repeat("字", MaxBodyLength+1)} {
		input.Body = body
		if _, err := service.SubmitReview(context.Background(), input); !errors.Is(err, ErrInvalidReviewBody) {
			t.Fatalf("submit invalid body = %v, want invalid review body", err)
		}
	}
	if store.created != nil {
		t.Fatal("invalid review reached the review store")
	}
	input.Body = strings.Repeat("字", MaxBodyLength)
	if _, err := service.SubmitReview(context.Background(), input); err != nil {
		t.Fatalf("submit body at character limit = %v", err)
	}
}

func TestReviewCurrentStatesAndAggregateIgnoreComments(t *testing.T) {
	service, _ := newReviewFixture(repository.LevelRead, "author", StateOpen)
	ctx := context.Background()
	read := GetInput{Actor: repository.User("reader", false), RepositoryID: testRepoID, Number: 7}
	for i, step := range []struct {
		reviewer string
		state    ReviewState
		currentA ReviewState
		currentB ReviewState
		want     ReviewAggregateState
	}{
		{"reviewer-a", ReviewStateComment, "", "", ReviewAggregateRequired},
		{"reviewer-a", ReviewStateApproved, ReviewStateApproved, "", ReviewAggregateApproved},
		{"reviewer-a", ReviewStateChangesRequested, ReviewStateChangesRequested, "", ReviewAggregateChangesRequested},
		{"reviewer-b", ReviewStateApproved, ReviewStateChangesRequested, ReviewStateApproved, ReviewAggregateChangesRequested},
		{"reviewer-a", ReviewStateComment, ReviewStateChangesRequested, ReviewStateApproved, ReviewAggregateChangesRequested},
		{"reviewer-a", ReviewStateApproved, ReviewStateApproved, ReviewStateApproved, ReviewAggregateApproved},
	} {
		review, err := service.SubmitReview(ctx, SubmitReviewInput{
			Actor: repository.User(step.reviewer, false), RepositoryID: read.RepositoryID, Number: read.Number,
			State: step.state,
		})
		if err != nil {
			t.Fatalf("submit review %d = %v", i, err)
		}
		summary, err := service.ListReviews(ctx, read)
		if err != nil {
			t.Fatalf("list reviews after submission %d = %v", i, err)
		}
		if summary.AggregateState != step.want || summary.CurrentByReviewer["reviewer-a"].State != step.currentA ||
			summary.CurrentByReviewer["reviewer-b"].State != step.currentB {
			t.Fatalf("submission %d: aggregate = %q, current decisions = %+v", i, summary.AggregateState, summary.CurrentByReviewer)
		}
		if len(summary.Reviews) != i+1 || summary.Reviews[0].ID != review.ID {
			t.Fatalf("submission %d: history = %+v", i, summary.Reviews)
		}
		if step.state != ReviewStateComment && summary.CurrentByReviewer[step.reviewer].ID != review.ID {
			t.Fatalf("submission %d did not replace the reviewer's decision", i)
		}
	}
}
