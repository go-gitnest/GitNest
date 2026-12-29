package notifications

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

// Event identifies the change recorded in the issue or comment transaction.
// Lifecycle events use their audit ID. A text edit uses its source ID and version.
type Event struct {
	ID         string
	IssueID    string
	ActorID    string
	Action     string
	Version    int
	MentionIDs []string
	// AssigneeIDs names accounts an assignment event just made responsible.
	// They are notified with the assigned reason even when they have never
	// participated in the thread.
	AssigneeIDs        []string
	OriginRepositoryID string // source repository for an issue transfer
}

const (
	CommentCreated   = "comment.created"
	IssueMentioned   = "issue.mentioned"
	CommentMentioned = "comment.mentioned"
	IssueAssigned    = "issue.assigned"
)

type candidate struct {
	userID, repositoryID string
	admin                bool
	reason               Reason
}

// FanOut writes the deliveries in the source transaction. A committed event
// and its inbox entries survive together, and replay cannot reset read state.
func (s *Service) FanOut(ctx context.Context, tx *sql.Tx, event Event) error {
	candidates, err := eventCandidates(ctx, tx, event)
	if err != nil || len(candidates) == 0 {
		return err
	}

	access := s.access(tx)
	var users, reasons []string
	origin := event.OriginRepositoryID
	if origin == "" {
		origin = candidates[0].repositoryID
	}
	for _, recipient := range candidates {
		principal := repository.User(recipient.userID, recipient.admin)
		allowed, err := canRead(ctx, access, principal, recipient.repositoryID)
		if err == nil && allowed && origin != recipient.repositoryID {
			allowed, err = canRead(ctx, access, principal, origin)
		}
		if err != nil {
			return fmt.Errorf("check notification recipient access: %w", err)
		}
		if allowed {
			users = append(users, recipient.userID)
			reasons = append(reasons, string(recipient.reason))
		}
	}
	if len(users) == 0 {
		return nil
	}

	publicID, err := uuid.NewRandom()
	if err != nil {
		return fmt.Errorf("generate notification thread identifier: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO notification_threads (issue_id, public_id)
		VALUES ($1, $2) ON CONFLICT (issue_id) DO NOTHING`,
		event.IssueID, base64.RawURLEncoding.EncodeToString(publicID[:])); err != nil {
		return fmt.Errorf("record notification thread: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO notifications (user_id, issue_id, repository_id, event_id, event_version, action, reason)
		SELECT recipient.user_id::uuid, $1, $2, $3, $4, $5, recipient.reason
		FROM unnest($6::text[], $7::text[]) AS recipient(user_id, reason)
		ON CONFLICT (user_id, action, event_id, event_version) DO NOTHING`,
		event.IssueID, origin, event.ID, event.Version, event.Action, users, reasons)
	if err != nil {
		return fmt.Errorf("record notifications: %w", err)
	}
	// The e-mail row is written on the same transaction as the inbox row. The
	// settings join makes a disabled account opt out at enqueue time, while an
	// absent settings row retains the default of enabled delivery.
	for i, userID := range users {
		outboxID, err := uuid.NewRandom()
		if err != nil {
			return fmt.Errorf("generate e-mail outbox identifier: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO email_outbox (id, user_id, issue_id, event_id, event_version, action, reason)
			SELECT $1, n.user_id, n.issue_id, n.event_id, n.event_version, n.action, n.reason
			FROM notifications n
			LEFT JOIN user_email_settings e ON e.user_id = n.user_id
			WHERE n.user_id = $2 AND n.action = $3 AND n.event_id = $4 AND n.event_version = $5
			  AND COALESCE(e.is_enabled, TRUE)
			ON CONFLICT (user_id, action, event_id, event_version) DO NOTHING`,
			outboxID, userID, event.Action, event.ID, event.Version); err != nil {
			return fmt.Errorf("record e-mail outbox row %d: %w", i, err)
		}
	}
	return nil
}

func eventCandidates(ctx context.Context, tx *sql.Tx, event Event) ([]candidate, error) {
	mentionOnly := event.Action == IssueMentioned || event.Action == CommentMentioned
	rows, err := tx.QueryContext(ctx, `
		WITH candidates AS (
		    SELECT user_id::uuid, 1 AS priority FROM unnest($2::text[]) AS mention(user_id)
		    UNION ALL
		    SELECT user_id::uuid, 2 AS priority FROM unnest($5::text[]) AS assignee(user_id)
		    UNION ALL
		    SELECT user_id, 2 FROM issue_assignees WHERE issue_id = $1 AND NOT $4 AND NOT $6
		    UNION ALL
		    SELECT author_id, 3 FROM issues WHERE id = $1 AND NOT $4
		    UNION ALL
		    SELECT author_id, 4 FROM issue_comments WHERE issue_id = $1 AND deleted_at IS NULL AND NOT $4
		    UNION ALL
		    SELECT user_id, 5 FROM thread_subscriptions WHERE issue_id = $1 AND mode = 'all' AND NOT $4
		)
		SELECT u.id, u.is_admin, i.repository_id, min(c.priority)
		FROM candidates c
		JOIN users u ON u.id = c.user_id AND u.status = 'active'
		JOIN issues i ON i.id = $1
		LEFT JOIN thread_subscriptions s ON s.issue_id = i.id AND s.user_id = u.id
		WHERE u.id IS DISTINCT FROM NULLIF($3, '')::uuid
		  AND COALESCE(s.mode <> 'ignore' AND NOT s.is_muted, TRUE)
		GROUP BY u.id, i.repository_id
		ORDER BY u.id`, event.IssueID, event.MentionIDs, event.ActorID, mentionOnly,
		event.AssigneeIDs, event.Action == IssueAssigned)
	if err != nil {
		return nil, fmt.Errorf("select notification recipients: %w", err)
	}
	defer rows.Close()

	reasons := [...]Reason{ReasonMentioned, ReasonAssigned, ReasonAuthor, ReasonCommented, ReasonSubscribed}
	var candidates []candidate
	for rows.Next() {
		var candidate candidate
		var priority int
		if err := rows.Scan(&candidate.userID, &candidate.admin, &candidate.repositoryID, &priority); err != nil {
			return nil, fmt.Errorf("read notification recipient: %w", err)
		}
		candidate.reason = reasons[priority-1]
		candidates = append(candidates, candidate)
	}
	return candidates, rows.Err()
}

func canRead(ctx context.Context, access RepositoryAccess, actor repository.Principal, repoID string) (bool, error) {
	_, _, err := access.Require(ctx, actor, repoID, repository.LevelRead)
	if errors.Is(err, repository.ErrNotFound) || errors.Is(err, repository.ErrForbidden) {
		return false, nil
	}
	return err == nil, err
}
