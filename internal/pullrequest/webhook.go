package pullrequest

import (
	"context"
	"database/sql"
	"fmt"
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
	key := pr.ID + ":" + strconv.Itoa(pr.Version)
	if err := event.Enqueue(ctx, tx, event.Occurrence{Name: event.EventPullRequest, Action: action,
		Key: key, RepositoryID: pr.RepositoryID, SenderID: actorID},
		event.PullRequestPayload{Number: pr.Number, PullRequest: payload}); err != nil {
		return err
	}
	switch action {
	case "opened", "synchronize", "reopened", "closed":
		// The internal event pins the comparison, including a fork's head.
		// Webhook subscribers still receive the separate redacted snapshot.
		_, err = tx.ExecContext(ctx, `
			INSERT INTO workflow_events (repository_id, head_repository_id, event_name, idempotency_key,
				actor_id, action, ref, base_ref, before_sha, head_sha, payload)
			VALUES ($1, $2, 'pull_request', $3, (SELECT id FROM users WHERE id = NULLIF($4, '')::uuid),
				$5::text, 'refs/heads/' || $6::text, $7::text, $8, $9::text,
				jsonb_build_object('action', $5::text, 'number', $10::bigint,
					'repository', jsonb_build_object('id', $1::uuid),
					'sender', jsonb_build_object('id', NULLIF($4, '')),
					'pull_request', jsonb_build_object('id', $11::uuid, 'number', $10::bigint,
						'state', $12::text, 'draft', $13::boolean, 'merged', $14::boolean,
						'head', jsonb_build_object('ref', $6::text, 'sha', $9::text, 'repo', jsonb_build_object('id', $2::uuid)),
						'base', jsonb_build_object('ref', $7::text, 'sha', $15::text))))
			ON CONFLICT (repository_id, event_name, idempotency_key) DO NOTHING`,
			pr.RepositoryID, pr.HeadRepositoryID, key, actorID, action, pr.HeadRef, pr.BaseRef,
			pr.MergeBaseOID, pr.ResolvedHeadOID, pr.Number, pr.ID, string(pr.State),
			pr.Draft, pr.State == StateMerged, pr.ResolvedBaseOID)
		if err != nil {
			return fmt.Errorf("enqueue pull-request workflow event: %w", err)
		}
	}
	return nil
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
