package notifications

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/go-gitnest/GitNest/internal/repository"
)

// GetSubscription returns the caller's preference. With no stored preference
// the thread follows ordinary participation and direct mentions.
func (s *Service) GetSubscription(ctx context.Context, actor repository.Principal, target Target) (Subscription, error) {
	if actor.IsAnonymous() {
		return Subscription{}, ErrSignInRequired
	}
	tx, err := s.readTransaction(ctx)
	if err != nil {
		return Subscription{}, err
	}
	defer tx.Rollback()
	issueID, err := s.subscriptionIssue(ctx, tx, actor, target, false)
	if err != nil {
		return Subscription{}, err
	}
	var sub Subscription
	err = tx.QueryRowContext(ctx, `
		SELECT mode, is_muted FROM thread_subscriptions WHERE issue_id = $1 AND user_id = $2`,
		issueID, actor.UserID).Scan(&sub.Mode, &sub.Muted)
	if errors.Is(err, sql.ErrNoRows) {
		return Subscription{Mode: ModeParticipating}, nil
	}
	return sub, err
}

func (s *Service) SetSubscription(ctx context.Context, actor repository.Principal, target Target, change Change) (Subscription, error) {
	if actor.IsAnonymous() {
		return Subscription{}, ErrSignInRequired
	}
	if change.Mode == nil && change.Muted == nil {
		return Subscription{}, ErrInvalidChange
	}
	if change.Mode != nil {
		switch *change.Mode {
		case ModeParticipating, ModeAll, ModeIgnore:
		default:
			return Subscription{}, ErrInvalidChange
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Subscription{}, err
	}
	defer tx.Rollback()
	issueID, err := s.subscriptionIssue(ctx, tx, actor, target, true)
	if err != nil {
		return Subscription{}, err
	}
	var sub Subscription
	err = tx.QueryRowContext(ctx, `
		INSERT INTO thread_subscriptions (issue_id, user_id, mode, is_muted)
		VALUES ($1, $2, COALESCE($3, 'participating'), COALESCE($4, FALSE))
		ON CONFLICT (issue_id, user_id) DO UPDATE
		SET mode = COALESCE($3, thread_subscriptions.mode),
		    is_muted = COALESCE($4, thread_subscriptions.is_muted)
		RETURNING mode, is_muted`, issueID, actor.UserID, change.Mode, change.Muted).
		Scan(&sub.Mode, &sub.Muted)
	if err != nil {
		return Subscription{}, fmt.Errorf("update thread subscription: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Subscription{}, err
	}
	return sub, nil
}

func (s *Service) subscriptionIssue(ctx context.Context, tx *sql.Tx, actor repository.Principal, target Target, lock bool) (string, error) {
	query := `SELECT i.id, i.repository_id FROM issues i WHERE i.repository_id = $1 AND i.number = $2`
	args := []any{target.RepositoryID, target.Number}
	if target.ThreadID != "" {
		query = `SELECT i.id, i.repository_id FROM issues i
			JOIN notification_threads t ON t.issue_id = i.id WHERE t.public_id = $1`
		args = []any{target.ThreadID}
	} else if target.RepositoryID == "" || target.Number < 1 {
		return "", ErrNotFound
	}
	if lock {
		// Hold the issue at the address whose repository access is checked.
		query += " FOR SHARE OF i"
	}
	var issueID, repoID string
	err := tx.QueryRowContext(ctx, query, args...).Scan(&issueID, &repoID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	ok, err := canRead(ctx, s.access(tx), actor, repoID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrNotFound
	}
	return issueID, nil
}
