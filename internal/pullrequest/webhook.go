package pullrequest

import (
	"context"
	"database/sql"
	"strconv"

	"github.com/go-gitnest/GitNest/internal/webhooks/event"
)

func webhookPullRequest(ctx context.Context, tx *sql.Tx, pr PullRequest) (event.PullRequest, error) {
	author, err := event.LoadAccount(ctx, tx, pr.AuthorID)
	if err != nil {
		return event.PullRequest{}, err
	}
	payload := event.PullRequest{ID: pr.ID, Number: pr.Number, Title: pr.Title, Body: pr.Body,
		State: string(pr.State), User: author, Base: event.Ref{Name: pr.BaseRef, SHA: pr.ResolvedBaseOID}, Draft: pr.Draft,
		Merged: pr.State == StateMerged, MergeCommitSHA: pr.MergeCommitOID, MergeMethod: string(pr.MergeMethod)}
	if payload.Merged {
		payload.State = "closed"
	}
	// Base-repository subscribers need a separate grant to read a fork. Avoid
	// placing any cross-repository head data in the shared event snapshot.
	if pr.HeadRepositoryID == pr.RepositoryID {
		payload.Head = &event.Ref{Name: pr.HeadRef, SHA: pr.ResolvedHeadOID}
	}
	return payload, nil
}

func enqueuePullRequestWebhook(ctx context.Context, tx *sql.Tx, pr PullRequest, action, actorID string) error {
	payload, err := webhookPullRequest(ctx, tx, pr)
	if err != nil {
		return err
	}
	return event.Enqueue(ctx, tx, event.Occurrence{Name: event.EventPullRequest, Action: action,
		Key: pr.ID + ":" + strconv.Itoa(pr.Version), RepositoryID: pr.RepositoryID, SenderID: actorID},
		event.PullRequestPayload{Number: pr.Number, PullRequest: payload})
}

func enqueueReviewWebhook(ctx context.Context, tx *sql.Tx, review Review) error {
	pr, err := readPullRequest(tx.QueryRowContext(ctx,
		`SELECT `+pullRequestReadColumns+` FROM pull_requests WHERE pull_requests.id = $1`, review.PullRequestID))
	if err != nil {
		return err
	}
	payload, err := webhookPullRequest(ctx, tx, pr)
	if err != nil {
		return err
	}
	reviewer, err := event.LoadAccount(ctx, tx, review.ReviewerID)
	if err != nil {
		return err
	}
	return event.Enqueue(ctx, tx, event.Occurrence{Name: event.EventPullRequestReview, Action: "submitted",
		Key: review.ID, RepositoryID: pr.RepositoryID, SenderID: review.ReviewerID},
		event.PullRequestReviewPayload{PullRequest: payload, Review: event.Review{ID: review.ID, State: string(review.State),
			Body: review.Body, User: reviewer, SubmittedAt: review.CreatedAt.UTC()}})
}
