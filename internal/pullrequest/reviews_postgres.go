package pullrequest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/go-gitnest/GitNest/internal/audit"
)

var _ ReviewStore = (*PostgresStore)(nil)

const reviewReadColumns = `id, pull_request_id, reviewer_id, state, body, head_oid, created_at, updated_at`

func readReview(row interface{ Scan(...any) error }) (Review, error) {
	var review Review
	var reviewerID sql.NullString
	err := row.Scan(&review.ID, &review.PullRequestID, &reviewerID, &review.State,
		&review.Body, &review.HeadOID, &review.CreatedAt, &review.UpdatedAt)
	if err != nil {
		return Review{}, err
	}
	review.ReviewerID = reviewerID.String
	return review, nil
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
