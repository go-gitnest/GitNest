package issues

import (
	"context"
	"fmt"

	"github.com/go-gitnest/GitNest/internal/references"
)

func (s *PostgresStore) Outgoing(ctx context.Context, issueID string) ([]references.Outgoing, error) {
	return references.NewSources(s.db).Outgoing(ctx, issueID)
}

// TimelineBatch projects existing records instead of keeping a second copy
// of the ledger, comments or links. Both reference directions share one
// issue_references row. The two predicates use the source and target indexes
// from 0011. Only the state fields of audit detail may reach a reader.
func (s *PostgresStore) TimelineBatch(ctx context.Context, issue Issue, after *Cursor, limit int) ([]TimelineRow, error) {
	var at, id any
	if after != nil {
		at, id = after.CreatedAt, after.ID
	}
	rows, err := s.db.QueryContext(ctx, `
		WITH events AS (
			SELECT id, created_at, action, actor_id,
			       detail #>> '{state,from}' AS previous_state, detail #>> '{state,to}' AS next_state,
			       NULL::uuid AS linked_repo, NULL::bigint AS linked_number, NULL::uuid AS comment_id
			FROM audit_events
			WHERE scope_type = 'issue' AND scope_id = $1
			  AND action IN ('issue.created', 'issue.closed', 'issue.reopened')
			UNION ALL
			SELECT id, created_at, 'commented', author_id, NULL, NULL, NULL, NULL, id
			FROM issue_comments WHERE issue_id = $1 AND deleted_at IS NULL
			UNION ALL
			SELECT id, created_at, 'referenced', NULL, NULL, NULL,
			       target_repository_id, target_number, source_comment_id
			FROM issue_references WHERE source_issue_id = $1
			UNION ALL
			SELECT r.id, r.created_at, 'cross-referenced', NULL, NULL, NULL,
			       i.repository_id, i.number, r.source_comment_id
			FROM issue_references r JOIN issues i ON i.id = r.source_issue_id
			WHERE r.target_repository_id = $2 AND r.target_number = $3
		), batch AS (
			SELECT * FROM events
			WHERE $4::timestamptz IS NULL OR (created_at, id) > ($4, $5::uuid)
			ORDER BY created_at, id LIMIT $6
		)
		SELECT b.id, b.created_at, b.action, COALESCE(actor.username, ''),
		       COALESCE(b.previous_state, ''), COALESCE(b.next_state, ''),
		       COALESCE(b.linked_repo::text, ''), COALESCE(owner.username, ''),
		       COALESCE(repo.name, ''), COALESCE(b.linked_number, 0),
		       CASE WHEN c.id IS NULL THEN 0 ELSE (
		           SELECT count(*) FROM issue_comments earlier
		           WHERE earlier.issue_id = c.issue_id
		             AND (earlier.created_at, earlier.id) <= (c.created_at, c.id)
		       ) END
		FROM batch b
		LEFT JOIN users actor ON actor.id = b.actor_id
		LEFT JOIN repositories repo ON repo.id = b.linked_repo
		LEFT JOIN users owner ON owner.id = repo.owner_id
		LEFT JOIN issue_comments c ON c.id = b.comment_id
		ORDER BY b.created_at, b.id`, issue.ID, issue.RepositoryID, issue.Number, at, id, limit)
	if err != nil {
		return nil, fmt.Errorf("read the issue timeline: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []TimelineRow
	for rows.Next() {
		var row TimelineRow
		if err := rows.Scan(&row.ID, &row.CreatedAt, &row.Action, &row.ActorName,
			&row.From, &row.To, &row.LinkedRepositoryID, &row.Owner,
			&row.Repository, &row.Number, &row.CommentNumber); err != nil {
			return nil, fmt.Errorf("read a timeline event: %w", err)
		}
		result = append(result, row)
	}
	return result, rows.Err()
}
