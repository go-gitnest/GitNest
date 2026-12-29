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
// issue_references row, and both linked-issue directions share one
// linked_issues row. The predicates use the source and target indexes
// from 0011 and 0034. Only the state fields and the closing pull
// request's identity may leave audit detail, and the service withholds
// that identity from a reader who cannot read its repository.
func (s *PostgresStore) TimelineBatch(ctx context.Context, issue Issue, after *Cursor, limit int) ([]TimelineRow, error) {
	var at, id any
	if after != nil {
		at, id = after.CreatedAt, after.ID
	}
	rows, err := s.db.QueryContext(ctx, `
		WITH events AS (
			SELECT audit.id AS event_id, audit.created_at AS event_created_at,
			       audit.action AS event_action, audit.actor_id AS event_actor_id,
			       audit.detail #>> '{state,from}' AS previous_state,
			       audit.detail #>> '{state,to}' AS next_state,
			       NULL::uuid AS linked_repo, NULL::bigint AS linked_number,
			       NULL::uuid AS comment_id,
			       NULLIF(audit.detail #>> '{closed_by_pull_request,repository_id}', '')::uuid AS closed_by_pr_repo,
			       NULLIF(audit.detail #>> '{closed_by_pull_request,number}', '')::bigint AS closed_by_pr_number,
			       audit.detail ->> 'assignee_username' AS assignee_name
			FROM audit_events AS audit
			WHERE audit.scope_type = 'issue' AND audit.scope_id = $1
			  AND audit.action IN ('issue.created', 'issue.closed', 'issue.reopened',
			                       'issue.assigned', 'issue.unassigned')
			UNION ALL
			SELECT comment.id, comment.created_at, 'commented', comment.author_id,
			       NULL, NULL, NULL, NULL, comment.id, NULL, NULL, NULL
			FROM issue_comments AS comment
			WHERE comment.issue_id = $1 AND comment.deleted_at IS NULL
			UNION ALL
			SELECT reference.id, reference.created_at, 'referenced', NULL, NULL, NULL,
			       reference.target_repository_id, reference.target_number,
			       reference.source_comment_id, NULL, NULL, NULL
			FROM issue_references AS reference WHERE reference.source_issue_id = $1
			UNION ALL
			SELECT reference.id, reference.created_at, 'cross-referenced', NULL, NULL, NULL,
			       source.repository_id, source.number, reference.source_comment_id, NULL, NULL, NULL
			FROM issue_references AS reference
			JOIN issues AS source ON source.id = reference.source_issue_id
			WHERE reference.target_repository_id = $2 AND reference.target_number = $3
			UNION ALL
			SELECT link.id, link.created_at,
			       CASE WHEN link.explicit OR link.closing_keyword THEN 'linked' ELSE 'cross-referenced' END,
			       link.created_by, NULL, NULL,
			       pull_request.repository_id, pull_request.number, NULL, NULL, NULL, NULL
			FROM linked_issues AS link
			JOIN pull_requests AS pull_request ON pull_request.id = link.pull_request_id
			WHERE link.issue_repository_id = $2 AND link.issue_number = $3
		), batch AS (
			SELECT event.event_id, event.event_created_at, event.event_action,
			       event.event_actor_id, event.previous_state, event.next_state,
			       event.linked_repo, event.linked_number, event.comment_id,
			       event.closed_by_pr_repo, event.closed_by_pr_number, event.assignee_name
			FROM events AS event
			WHERE $4::timestamptz IS NULL OR (event.event_created_at, event.event_id) > ($4, $5::uuid)
			ORDER BY event.event_created_at, event.event_id LIMIT $6
		)
		SELECT batch.event_id AS event_id,
		       batch.event_created_at AS event_created_at,
		       batch.event_action AS event_action,
		       COALESCE(actor.username, '') AS event_actor_name,
		       COALESCE(batch.previous_state, '') AS previous_state,
		       COALESCE(batch.next_state, '') AS next_state,
		       COALESCE(batch.linked_repo::text, '') AS linked_repository_id,
		       COALESCE(owner.username, '') AS linked_owner,
		       COALESCE(repo.name, '') AS linked_repository,
		       COALESCE(batch.linked_number, 0) AS linked_number,
		       CASE WHEN comment.id IS NULL THEN 0 ELSE (
		           SELECT count(*) FROM issue_comments AS earlier
		           WHERE earlier.issue_id = comment.issue_id
		             AND (earlier.created_at, earlier.id) <= (comment.created_at, comment.id)
		       ) END AS comment_number,
		       COALESCE(batch.closed_by_pr_repo::text, '') AS closed_by_pr_repository_id,
		       COALESCE(pr_owner.username, '') AS closed_by_pr_owner,
		       COALESCE(pr_repo.name, '') AS closed_by_pr_repository,
		       COALESCE(batch.closed_by_pr_number, 0) AS closed_by_pr_number,
		       COALESCE(batch.assignee_name, '') AS assignee_name
		FROM batch
		LEFT JOIN users AS actor ON actor.id = batch.event_actor_id
		LEFT JOIN repositories AS repo ON repo.id = batch.linked_repo
		LEFT JOIN users AS owner ON owner.id = repo.owner_id
		LEFT JOIN issue_comments AS comment ON comment.id = batch.comment_id
		LEFT JOIN repositories AS pr_repo ON pr_repo.id = batch.closed_by_pr_repo
		LEFT JOIN users AS pr_owner ON pr_owner.id = pr_repo.owner_id
		ORDER BY batch.event_created_at, batch.event_id`, issue.ID, issue.RepositoryID, issue.Number, at, id, limit)
	if err != nil {
		return nil, fmt.Errorf("read the issue timeline: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []TimelineRow
	for rows.Next() {
		var row TimelineRow
		if err := rows.Scan(&row.ID, &row.CreatedAt, &row.Action, &row.ActorName,
			&row.From, &row.To, &row.LinkedRepositoryID, &row.Owner,
			&row.Repository, &row.Number, &row.CommentNumber,
			&row.ClosedByPullRequestRepositoryID, &row.ClosedByPullRequestOwner,
			&row.ClosedByPullRequestRepository, &row.ClosedByPullRequestNumber,
			&row.AssigneeName); err != nil {
			return nil, fmt.Errorf("read a timeline event: %w", err)
		}
		result = append(result, row)
	}
	return result, rows.Err()
}
