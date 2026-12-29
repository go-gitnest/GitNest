package pullrequest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/jackc/pgx/v5/pgconn"
)

var _ ReviewRequirementStore = (*PostgresStore)(nil)

func (s *PostgresStore) GetReviewRequirement(ctx context.Context, repositoryID string) (ReviewRequirement, error) {
	if s == nil || s.db == nil {
		return ReviewRequirement{}, errReviewRequirementStore
	}
	return readReviewRequirement(ctx, s.db, repositoryID)
}

func readReviewRequirement(ctx context.Context, queryer reviewQueryer, repositoryID string) (ReviewRequirement, error) {
	// A single query reads the settings and reviewer list from the same snapshot.
	rows, err := queryer.QueryContext(ctx, `
		SELECT requirement.minimum_approvals, requirement.author_counts, requirement.dismiss_stale_approvals,
		       users.id, users.username
		FROM review_requirements AS requirement
		LEFT JOIN review_requirement_reviewers AS reviewer ON reviewer.repository_id = requirement.repository_id
		LEFT JOIN users ON users.id = reviewer.reviewer_id
		WHERE requirement.repository_id = $1
		ORDER BY users.username_folded, users.id`, repositoryID)
	if err != nil {
		return ReviewRequirement{}, fmt.Errorf("read review requirement: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var requirement ReviewRequirement
	for rows.Next() {
		var reviewerID, username sql.NullString
		if err := rows.Scan(&requirement.MinimumApprovals, &requirement.AuthorCounts, &requirement.DismissStaleApprovals,
			&reviewerID, &username); err != nil {
			return ReviewRequirement{}, fmt.Errorf("read review requirement: %w", err)
		}
		if reviewerID.Valid {
			requirement.RequiredReviewers = append(requirement.RequiredReviewers, RequiredReviewer{
				UserID: reviewerID.String, Username: username.String,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return ReviewRequirement{}, fmt.Errorf("read review requirement: %w", err)
	}
	return requirement, nil
}

func (s *PostgresStore) SetReviewRequirement(ctx context.Context, input StoreSetReviewRequirement) (ReviewRequirement, error) {
	if s == nil || s.db == nil {
		return ReviewRequirement{}, errReviewRequirementStore
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReviewRequirement{}, fmt.Errorf("begin review requirement update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// The repository lock also serializes publication with a first policy
	// write, when there is no policy row to lock.
	if err := lockReviewPolicy(ctx, tx, input.RepositoryID); err != nil {
		return ReviewRequirement{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO review_requirements (repository_id, minimum_approvals, author_counts, dismiss_stale_approvals)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (repository_id) DO UPDATE SET minimum_approvals = EXCLUDED.minimum_approvals,
		    author_counts = EXCLUDED.author_counts, dismiss_stale_approvals = EXCLUDED.dismiss_stale_approvals,
		    updated_at = statement_timestamp()`,
		input.RepositoryID, input.MinimumApprovals, input.AuthorCounts, input.DismissStaleApprovals); err != nil {
		return ReviewRequirement{}, fmt.Errorf("write review requirement: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM review_requirement_reviewers WHERE repository_id = $1`, input.RepositoryID); err != nil {
		return ReviewRequirement{}, fmt.Errorf("replace required reviewers: %w", err)
	}
	if len(input.RequiredReviewerIDs) != 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO review_requirement_reviewers (repository_id, reviewer_id)
			SELECT $1, reviewer_id::uuid FROM unnest($2::text[]) AS reviewer(reviewer_id)`,
			input.RepositoryID, input.RequiredReviewerIDs); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.ConstraintName == "review_requirement_reviewers_reviewer_id_fkey" {
				return ReviewRequirement{}, ErrInvalidRequiredReviewer
			}
			return ReviewRequirement{}, fmt.Errorf("write required reviewers: %w", err)
		}
	}
	requirement, err := readReviewRequirement(ctx, tx, input.RepositoryID)
	if err != nil {
		return ReviewRequirement{}, err
	}
	if err := audit.Record(ctx, tx, input.Event); err != nil {
		return ReviewRequirement{}, fmt.Errorf("record review requirement update: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ReviewRequirement{}, fmt.Errorf("commit review requirement update: %w", err)
	}
	return requirement, nil
}

func (s *PostgresStore) LoadReviewRequirementSnapshot(ctx context.Context, repositoryID string, number int64) (ReviewRequirementSnapshot, error) {
	if s == nil || s.db == nil {
		return ReviewRequirementSnapshot{}, errReviewRequirementStore
	}
	// A policy write, head update or review submission may commit during this
	// read. All three queries must agree on the same committed snapshot.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ReviewRequirementSnapshot{}, fmt.Errorf("begin review requirement evaluation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	_, snapshot, err := loadReviewRequirementSnapshot(ctx, tx, repositoryID, number)
	if err != nil {
		return ReviewRequirementSnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return ReviewRequirementSnapshot{}, fmt.Errorf("finish review requirement evaluation: %w", err)
	}
	return snapshot, nil
}

func loadReviewRequirementSnapshot(ctx context.Context, tx *sql.Tx, repositoryID string, number int64) (string, ReviewRequirementSnapshot, error) {
	var snapshot ReviewRequirementSnapshot
	var pullRequestID string
	err := tx.QueryRowContext(ctx, `
		SELECT id, COALESCE(author_id::text, ''), resolved_head_oid FROM pull_requests
		WHERE repository_id = $1 AND number = $2`, repositoryID, number).
		Scan(&pullRequestID, &snapshot.AuthorID, &snapshot.HeadOID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ReviewRequirementSnapshot{}, ErrNotFound
	}
	if err != nil {
		return "", ReviewRequirementSnapshot{}, fmt.Errorf("read pull request for review requirement evaluation: %w", err)
	}
	snapshot, err = loadReviewSnapshot(ctx, tx, repositoryID, pullRequestID, snapshot)
	return pullRequestID, snapshot, err
}

func loadReviewSnapshot(ctx context.Context, tx *sql.Tx, repositoryID, pullRequestID string, snapshot ReviewRequirementSnapshot) (ReviewRequirementSnapshot, error) {
	var err error
	snapshot.Requirement, err = readReviewRequirement(ctx, tx, repositoryID)
	if err != nil {
		return ReviewRequirementSnapshot{}, err
	}
	snapshot.Reviews, err = listReviews(ctx, tx, pullRequestID)
	return snapshot, err
}

func lockReviewPolicy(ctx context.Context, tx *sql.Tx, repositoryID string) error {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM repositories WHERE id = $1 FOR NO KEY UPDATE`, repositoryID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lock repository for review policy: %w", err)
	}
	return nil
}
