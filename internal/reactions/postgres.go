package reactions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

type PostgresStore struct{ db *sql.DB }

func NewPostgresStore(db *sql.DB) *PostgresStore { return &PostgresStore{db: db} }

// A row lock serializes toggles with each other, transfers and deletion.
// Both kinds of target must still belong to the authorized repository.
func (s *PostgresStore) Toggle(ctx context.Context, input StoreToggle) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	t := input.Target
	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM issues WHERE repository_id=$1 AND id=$2 FOR UPDATE`, t.RepositoryID, t.IssueID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("lock issue: %w", err)
	}
	var issueID, commentID any = t.IssueID, nil
	if t.Kind == TargetComment {
		err = tx.QueryRowContext(ctx, `SELECT id FROM issue_comments WHERE issue_id=$1 AND id=$2 AND deleted_at IS NULL FOR UPDATE`, t.IssueID, t.CommentID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrNotFound
		}
		if err != nil {
			return false, fmt.Errorf("lock comment: %w", err)
		}
		issueID, commentID = nil, t.CommentID
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM issue_reactions
		WHERE (issue_id=$1 OR comment_id=$2) AND user_id=$3 AND emoji=$4`,
		issueID, commentID, input.UserID, input.Emoji)
	if err != nil {
		return false, fmt.Errorf("remove reaction: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		_, err = tx.ExecContext(ctx, `INSERT INTO issue_reactions (id, issue_id, comment_id, user_id, emoji) VALUES ($1,$2,$3,$4,$5)`, input.ID, issueID, commentID, input.UserID, input.Emoji)
		if err != nil {
			return false, fmt.Errorf("add reaction: %w", err)
		}
	}
	return n == 0, tx.Commit()
}

func (s *PostgresStore) List(ctx context.Context, target Target, current string) ([]Reaction, error) {
	query := `SELECT COALESCE(r.emoji,''), count(r.id), COALESCE(bool_or(r.user_id::text=$3),false) FROM issues i `
	args := []any{target.RepositoryID, target.IssueID, current}
	if target.Kind == TargetComment {
		query += `JOIN issue_comments c ON c.issue_id=i.id AND c.id=$4 AND c.deleted_at IS NULL
			LEFT JOIN issue_reactions r ON r.comment_id=c.id `
		args = append(args, target.CommentID)
	} else {
		query += `LEFT JOIN issue_reactions r ON r.issue_id=i.id `
	}
	rows, err := s.db.QueryContext(ctx, query+`WHERE i.repository_id=$1 AND i.id=$2 GROUP BY r.emoji ORDER BY r.emoji`, args...)
	if err != nil {
		return nil, fmt.Errorf("list reactions: %w", err)
	}
	defer rows.Close()
	var result []Reaction
	for rows.Next() {
		var r Reaction
		if err := rows.Scan(&r.Emoji, &r.Count, &r.Reacted); err != nil {
			return nil, err
		}
		if result == nil {
			result = []Reaction{}
		}
		if r.Count > 0 {
			result = append(result, r)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if result == nil {
		return nil, ErrNotFound
	}
	return result, nil
}
