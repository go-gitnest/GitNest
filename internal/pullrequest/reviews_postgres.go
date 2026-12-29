package pullrequest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/go-gitnest/GitNest/internal/audit"
)

var _ ReviewStore = (*PostgresStore)(nil)

const (
	actionReviewDismissed = "pull_request.review_dismissed"
	reviewReadColumns     = `id, pull_request_id, reviewer_id, state, body, head_oid, created_at, updated_at,
		dismissed_at, dismissal_reason, dismissal_actor_kind, dismissal_actor_id, dismissal_head_oid`
)

func readReview(row interface{ Scan(...any) error }) (Review, error) {
	var review Review
	var reviewerID, dismissalReason, dismissalActorKind, dismissalActorID, dismissalHeadOID sql.NullString
	var dismissedAt sql.NullTime
	err := row.Scan(&review.ID, &review.PullRequestID, &reviewerID, &review.State,
		&review.Body, &review.HeadOID, &review.CreatedAt, &review.UpdatedAt,
		&dismissedAt, &dismissalReason, &dismissalActorKind, &dismissalActorID, &dismissalHeadOID)
	if err != nil {
		return Review{}, err
	}
	review.ReviewerID = reviewerID.String
	if dismissedAt.Valid {
		review.Dismissal = &ReviewDismissal{
			At: dismissedAt.Time, Reason: dismissalReason.String, ActorKind: audit.ActorKind(dismissalActorKind.String),
			ActorID: dismissalActorID.String, OldHeadOID: review.HeadOID, NewHeadOID: dismissalHeadOID.String,
		}
	}
	return review, nil
}

// dismissStaleApprovals runs under the same pull-request lock as the head
// update and review submission. The policy only dismisses approvals. Comments
// and requests for changes survive a head update.
func dismissStaleApprovals(ctx context.Context, tx *sql.Tx, repositoryID, pullRequestID, oldHeadOID, newHeadOID, actorID string, actorKind audit.ActorKind) error {
	if actorID == "" {
		actorKind = audit.ActorSystem
	} else if actorKind == "" {
		actorKind = audit.ActorUser
	}
	rows, err := tx.QueryContext(ctx, `
		UPDATE reviews
		SET dismissed_at = statement_timestamp(), dismissal_reason = $5,
		    dismissal_actor_kind = $6, dismissal_actor_id = $7, dismissal_head_oid = $4, updated_at = statement_timestamp()
		WHERE pull_request_id = $1 AND head_oid = $3 AND state = 'approved' AND dismissed_at IS NULL
		  AND EXISTS (SELECT 1 FROM review_requirements WHERE repository_id = $2 AND dismiss_stale_approvals)
		RETURNING id`, pullRequestID, repositoryID, oldHeadOID, newHeadOID, ReviewDismissalHeadChanged, actorKind, nullableString(actorID))
	if err != nil {
		return fmt.Errorf("dismiss stale approvals: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var reviewIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("read dismissed approval: %w", err)
		}
		reviewIDs = append(reviewIDs, id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("dismiss stale approvals: %w", err)
	}
	detail := map[string]any{
		"reason": ReviewDismissalHeadChanged, "old_head_oid": oldHeadOID, "new_head_oid": newHeadOID,
	}
	if actorID != "" {
		detail["comparison_actor_id"] = actorID
	}
	for _, reviewID := range reviewIDs {
		if err := recordEvent(ctx, tx, audit.Event{
			Action: actionReviewDismissed, ActorKind: audit.ActorSystem,
			ScopeType: audit.ScopePullRequest, ScopeID: pullRequestID,
			SubjectType: audit.SubjectReview, SubjectID: reviewID,
			Detail: detail,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *PostgresStore) CreateReview(ctx context.Context, input StoreCreateReview) (Review, error) {
	if s == nil || s.db == nil {
		return Review{}, errReviewStore
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Review{}, fmt.Errorf("begin review submission: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	review := input.Review
	// Hold the PR stable through commit. Its version changes when the head or
	// lifecycle state changes, so a stale submission cannot record a decision.
	var (
		version int
		headOID string
	)
	err = tx.QueryRowContext(ctx, `SELECT version, resolved_head_oid FROM pull_requests WHERE id = $1 FOR SHARE`,
		review.PullRequestID).Scan(&version, &headOID)
	if errors.Is(err, sql.ErrNoRows) {
		return Review{}, ErrNotFound
	}
	if err != nil {
		return Review{}, fmt.Errorf("lock pull request for review: %w", err)
	}
	if version != input.ExpectedVersion || headOID != review.HeadOID {
		return Review{}, ErrConflict
	}

	created, err := readReview(tx.QueryRowContext(ctx, `
		INSERT INTO reviews (id, pull_request_id, reviewer_id, state, body, head_oid)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING `+reviewReadColumns,
		review.ID, review.PullRequestID, review.ReviewerID, string(review.State), review.Body, review.HeadOID))
	if err != nil {
		return Review{}, fmt.Errorf("insert review: %w", err)
	}
	if err := audit.Record(ctx, tx, input.Event); err != nil {
		return Review{}, fmt.Errorf("record pull-request review event: %w", err)
	}
	if err := enqueueReviewWebhook(ctx, tx, created); err != nil {
		return Review{}, err
	}
	if err := tx.Commit(); err != nil {
		return Review{}, fmt.Errorf("commit review submission: %w", err)
	}
	return created, nil
}

func (s *PostgresStore) ListReviews(ctx context.Context, pullRequestID string) ([]Review, error) {
	if s == nil || s.db == nil {
		return nil, errReviewStore
	}
	return listReviews(ctx, s.db, pullRequestID)
}

type reviewQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func listReviews(ctx context.Context, queryer reviewQueryer, pullRequestID string) ([]Review, error) {
	// The reviews_pull_request_id_created_at_idx index provides this order.
	rows, err := queryer.QueryContext(ctx, `SELECT `+reviewReadColumns+` FROM reviews
		WHERE pull_request_id = $1 ORDER BY created_at DESC, id DESC`, pullRequestID)
	if err != nil {
		return nil, fmt.Errorf("list pull-request reviews: %w", err)
	}
	defer func() { _ = rows.Close() }()
	reviews := []Review{}
	for rows.Next() {
		review, err := readReview(rows)
		if err != nil {
			return nil, fmt.Errorf("read pull-request review: %w", err)
		}
		reviews = append(reviews, review)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list pull-request reviews: %w", err)
	}
	return reviews, nil
}
