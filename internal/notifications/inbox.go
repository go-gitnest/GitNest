package notifications

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/go-gitnest/GitNest/internal/repository"
)

// List returns the caller's visible threads, newest activity first.
func (s *Service) List(ctx context.Context, actor repository.Principal, unreadOnly bool, limit, offset int) (Page, error) {
	if actor.IsAnonymous() {
		return Page{}, ErrSignInRequired
	}
	tx, err := s.readTransaction(ctx)
	if err != nil {
		return Page{}, err
	}
	defer tx.Rollback()

	allowed, err := s.visibleRepositories(ctx, tx, actor, "")
	if err != nil {
		return Page{}, err
	}
	limit = pageSize(limit)
	threads, err := listThreads(ctx, tx, actor.UserID, allowed, "", unreadOnly, limit+1, max(offset, 0))
	if err != nil {
		return Page{}, err
	}
	return Page{Threads: threads[:min(len(threads), limit)], HasMore: len(threads) > limit}, nil
}

// GetThread shows the caller's notifications within one thread.
func (s *Service) GetThread(ctx context.Context, actor repository.Principal, threadID string, limit, offset int) (ThreadPage, error) {
	if actor.IsAnonymous() {
		return ThreadPage{}, ErrSignInRequired
	}
	if threadID == "" {
		return ThreadPage{}, ErrNotFound
	}
	tx, err := s.readTransaction(ctx)
	if err != nil {
		return ThreadPage{}, err
	}
	defer tx.Rollback()

	allowed, err := s.visibleRepositories(ctx, tx, actor, threadID)
	if err != nil {
		return ThreadPage{}, err
	}
	threads, err := listThreads(ctx, tx, actor.UserID, allowed, threadID, false, 1, 0)
	if err != nil {
		return ThreadPage{}, err
	}
	if len(threads) == 0 {
		return ThreadPage{}, ErrNotFound
	}

	limit = pageSize(limit)
	rows, err := tx.QueryContext(ctx, `
		SELECT n.action, n.reason, n.created_at, n.read_at
		FROM notifications n
		JOIN notification_threads t ON t.issue_id = n.issue_id
		WHERE n.user_id = $1 AND t.public_id = $2
		  AND n.repository_id = ANY(ARRAY(SELECT unnest($3::text[])::uuid))
		ORDER BY n.created_at DESC, n.event_id DESC, n.event_version DESC, n.action DESC
		LIMIT $4 OFFSET $5`, actor.UserID, threadID, allowed, limit+1, max(offset, 0))
	if err != nil {
		return ThreadPage{}, fmt.Errorf("list events in a notification thread: %w", err)
	}
	defer rows.Close()
	events := make([]Notification, 0, limit)
	for rows.Next() {
		var event Notification
		if err := rows.Scan(&event.Action, &event.Reason, &event.CreatedAt, &event.ReadAt); err != nil {
			return ThreadPage{}, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return ThreadPage{}, err
	}
	return ThreadPage{Thread: threads[0], Events: events[:min(len(events), limit)], HasMore: len(events) > limit}, nil
}

func listThreads(ctx context.Context, tx *sql.Tx, userID string, allowed []string, threadID string, unread bool, limit, offset int) ([]Thread, error) {
	rows, err := tx.QueryContext(ctx, `
		WITH latest AS (
		    SELECT DISTINCT ON (n.issue_id) n.issue_id, t.public_id, n.action, n.reason, n.created_at, n.read_at,
		        count(*) OVER (PARTITION BY n.issue_id) AS event_count,
		        count(*) FILTER (WHERE n.read_at IS NULL) OVER (PARTITION BY n.issue_id) AS unread_count
		    FROM notifications n
		    JOIN notification_threads t ON t.issue_id = n.issue_id
		    JOIN issues i ON i.id = n.issue_id
		    WHERE n.user_id = $1 AND ($3 = '' OR t.public_id = $3)
		      AND n.repository_id = ANY(ARRAY(SELECT unnest($2::text[])::uuid))
		      AND i.repository_id = ANY(ARRAY(SELECT unnest($2::text[])::uuid))
		    ORDER BY n.issue_id, n.created_at DESC, n.event_id DESC, n.event_version DESC, n.action DESC
		)
		SELECT l.public_id, COALESCE(o.login, u.username), r.name, i.number, i.title,
		       l.action, l.reason, l.created_at, l.read_at, l.unread_count, l.event_count,
		       COALESCE(s.mode, 'participating'), COALESCE(s.is_muted, FALSE)
		FROM latest l
		JOIN issues i ON i.id = l.issue_id
		JOIN repositories r ON r.id = i.repository_id
		LEFT JOIN users u ON u.id = r.owner_id
		LEFT JOIN organizations o ON o.id = r.organization_id
		LEFT JOIN thread_subscriptions s ON s.issue_id = i.id AND s.user_id = $1
		WHERE NOT $4 OR l.unread_count > 0
		ORDER BY l.created_at DESC, l.public_id
		LIMIT $5 OFFSET $6`, userID, allowed, threadID, unread, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list notification threads: %w", err)
	}
	defer rows.Close()
	threads := make([]Thread, 0, limit)
	for rows.Next() {
		var t Thread
		if err := rows.Scan(&t.ID, &t.Owner, &t.Repository, &t.Number, &t.Title,
			&t.Latest.Action, &t.Latest.Reason, &t.Latest.CreatedAt, &t.Latest.ReadAt,
			&t.Unread, &t.Total, &t.Subscription.Mode, &t.Subscription.Muted); err != nil {
			return nil, err
		}
		threads = append(threads, t)
	}
	return threads, rows.Err()
}

// visibleRepositories checks each repository once, before counting, paging or
// returning inbox records. A move can require access to two repositories.
func (s *Service) visibleRepositories(ctx context.Context, tx *sql.Tx, actor repository.Principal, threadID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT scope.repository_id
		FROM notifications n
		JOIN issues i ON i.id = n.issue_id
		JOIN notification_threads t ON t.issue_id = n.issue_id
		CROSS JOIN LATERAL (VALUES (n.repository_id), (i.repository_id)) AS scope(repository_id)
		WHERE n.user_id = $1 AND ($2 = '' OR t.public_id = $2)`, actor.UserID, threadID)
	if err != nil {
		return nil, fmt.Errorf("select repositories for the notification inbox: %w", err)
	}
	defer rows.Close()
	var repos []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		repos = append(repos, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	access := s.access(tx)
	var allowed []string
	for _, id := range repos {
		ok, err := canRead(ctx, access, actor, id)
		if err != nil {
			return nil, err
		}
		if ok {
			allowed = append(allowed, id)
		}
	}
	return allowed, nil
}

func (s *Service) MarkRead(ctx context.Context, actor repository.Principal, threadID string) error {
	if threadID == "" {
		return ErrNotFound
	}
	return s.markRead(ctx, actor, threadID)
}

func (s *Service) MarkAllRead(ctx context.Context, actor repository.Principal) error {
	return s.markRead(ctx, actor, "")
}

func (s *Service) markRead(ctx context.Context, actor repository.Principal, threadID string) error {
	if actor.IsAnonymous() {
		return ErrSignInRequired
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	allowed, err := s.visibleRepositories(ctx, tx, actor, threadID)
	if err != nil {
		return err
	}
	const visible = `
		n.user_id = $1 AND n.issue_id = t.issue_id AND n.issue_id = i.id
		AND n.repository_id = ANY(ARRAY(SELECT unnest($2::text[])::uuid))
		AND i.repository_id = ANY(ARRAY(SELECT unnest($2::text[])::uuid))
		AND ($3 = '' OR t.public_id = $3)`
	if threadID != "" {
		var exists bool
		err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM notifications n, notification_threads t, issues i WHERE`+visible+`)`,
			actor.UserID, allowed, threadID).Scan(&exists)
		if err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE notifications n SET read_at = NOW()
		FROM notification_threads t, issues i WHERE n.read_at IS NULL AND`+visible,
		actor.UserID, allowed, threadID)
	if err != nil {
		return fmt.Errorf("mark notifications as read: %w", err)
	}
	return tx.Commit()
}
