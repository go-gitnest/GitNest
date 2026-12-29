package pullrequest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/notifications"
	"github.com/go-gitnest/GitNest/internal/references"
	"github.com/go-gitnest/GitNest/internal/repository"
)

var _ LinkedIssueStore = (*PostgresStore)(nil)

// syncLinkedIssuesTx replaces the body-derived marks (closing_keyword,
// referenced) with the targets the current body names, inside the
// caller's transaction. Explicit links are untouched: a body edit can
// neither create nor withdraw a sidebar link. A row left with no mark
// is deleted, which is what makes editing a keyword out of the body
// withdraw its closing intent.
func syncLinkedIssuesTx(ctx context.Context, tx *sql.Tx, pr PullRequest, actorID string, targets []LinkedTarget) error {
	// The pull request naming itself is ordinary text, not a link. The
	// number is only known here, where the row exists.
	kept := make([]LinkedTarget, 0, len(targets))
	for _, target := range targets {
		if target.RepositoryID == pr.RepositoryID && target.Number == pr.Number {
			continue
		}
		kept = append(kept, target)
	}
	repositories := make([]string, 0, len(kept))
	numbers := make([]int64, 0, len(kept))
	for _, target := range kept {
		repositories = append(repositories, target.RepositoryID)
		numbers = append(numbers, target.Number)
	}
	// Withdraw the body marks from everything the body no longer
	// names. A row with no explicit link is deleted outright; an
	// explicitly linked row keeps its explicit mark. Deleting first
	// is what keeps the mark check constraint satisfied throughout:
	// clearing the body marks of a row that would be left with none
	// is exactly the state the constraint refuses.
	const unnamed = `
		  AND NOT EXISTS (
		      SELECT 1 FROM unnest($2::uuid[], $3::bigint[]) AS named(repository_id, number)
		      WHERE named.repository_id = link.issue_repository_id
		        AND named.number = link.issue_number
		  )`
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM linked_issues AS link
		WHERE link.pull_request_id = $1 AND NOT link.explicit`+unnamed,
		pr.ID, repositories, numbers); err != nil {
		return fmt.Errorf("delete stale linked issues: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE linked_issues AS link
		SET closing_keyword = FALSE, referenced = FALSE, updated_at = statement_timestamp()
		WHERE link.pull_request_id = $1
		  AND (link.closing_keyword OR link.referenced)`+unnamed,
		pr.ID, repositories, numbers); err != nil {
		return fmt.Errorf("withdraw stale linked-issue body marks: %w", err)
	}
	for _, target := range kept {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO linked_issues
				(id, pull_request_id, issue_repository_id, issue_number,
				 explicit, closing_keyword, referenced, created_by)
			VALUES ($1, $2, $3, $4, FALSE, $5, TRUE, $6)
			ON CONFLICT ON CONSTRAINT linked_issues_pull_request_issue_key
			DO UPDATE SET closing_keyword = EXCLUDED.closing_keyword,
			              referenced = TRUE,
			              updated_at = statement_timestamp()`,
			newPullRequestIdentifier(), pr.ID, target.RepositoryID, target.Number,
			target.Closing, nullableString(actorID)); err != nil {
			return fmt.Errorf("record linked issue from body: %w", err)
		}
	}
	return nil
}

const linkedIssueColumns = `
	link.id AS linked_issue_id,
	link.pull_request_id AS linked_pull_request_id,
	link.issue_repository_id AS linked_issue_repository_id,
	COALESCE(owner.username, '') AS linked_issue_owner,
	issue_repository.name AS linked_issue_repository,
	link.issue_number AS linked_issue_number,
	COALESCE(issue.title, '') AS linked_issue_title,
	COALESCE(issue.state, '') AS linked_issue_state,
	link.explicit AS linked_explicit,
	link.closing_keyword AS linked_closing_keyword,
	link.referenced AS linked_referenced,
	COALESCE(link.created_by::text, '') AS linked_created_by,
	link.created_at AS linked_created_at,
	link.closed_at AS linked_closed_at`

const linkedIssueJoins = `
	FROM linked_issues AS link
	JOIN repositories AS issue_repository ON issue_repository.id = link.issue_repository_id
	LEFT JOIN users AS owner ON owner.id = issue_repository.owner_id
	LEFT JOIN issues AS issue
		ON issue.repository_id = link.issue_repository_id AND issue.number = link.issue_number`

func scanLinkedIssue(row interface{ Scan(...any) error }) (LinkedIssue, error) {
	var link LinkedIssue
	var closedAt sql.NullTime
	if err := row.Scan(&link.ID, &link.PullRequestID, &link.RepositoryID, &link.Owner,
		&link.Repository, &link.Number, &link.Title, &link.State, &link.Explicit,
		&link.ClosingKeyword, &link.Referenced, &link.CreatedBy, &link.CreatedAt, &closedAt); err != nil {
		return LinkedIssue{}, err
	}
	if closedAt.Valid {
		at := closedAt.Time
		link.ClosedAt = &at
	}
	return link, nil
}

// ListLinkedIssues returns every recorded relationship for a pull
// request, oldest first. Visibility filtering is the service's, because
// it is per reader.
func (s *PostgresStore) ListLinkedIssues(ctx context.Context, pullRequestID string) ([]LinkedIssue, error) {
	if s == nil || s.db == nil {
		return nil, errLinkedIssuesNotConfigured
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+linkedIssueColumns+linkedIssueJoins+`
		WHERE link.pull_request_id = $1
		ORDER BY link.created_at, link.id`, pullRequestID)
	if err != nil {
		return nil, fmt.Errorf("list linked issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	links := []LinkedIssue{}
	for rows.Next() {
		link, err := scanLinkedIssue(rows)
		if err != nil {
			return nil, fmt.Errorf("read linked issue: %w", err)
		}
		links = append(links, link)
	}
	return links, rows.Err()
}

// LinkIssue records an explicit link. The target must be an existing
// issue: a sidebar link names a chosen issue, unlike a closing keyword
// which may be written ahead of one. A missing issue and a number
// belonging to a pull request are the same not-found.
func (s *PostgresStore) LinkIssue(ctx context.Context, input StoreLinkIssue) (LinkedIssue, error) {
	if s == nil || s.db == nil {
		return LinkedIssue{}, errLinkedIssuesNotConfigured
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LinkedIssue{}, fmt.Errorf("begin link issue: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var issueID string
	err = tx.QueryRowContext(ctx, `
		SELECT issue.id AS issue_id FROM issues AS issue
		WHERE issue.repository_id = $1 AND issue.number = $2`,
		input.IssueRepositoryID, input.IssueNumber).Scan(&issueID)
	if errors.Is(err, sql.ErrNoRows) {
		return LinkedIssue{}, ErrNotFound
	}
	if err != nil {
		return LinkedIssue{}, fmt.Errorf("read issue to link: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO linked_issues
			(id, pull_request_id, issue_repository_id, issue_number,
			 explicit, closing_keyword, referenced, created_by)
		VALUES ($1, $2, $3, $4, TRUE, FALSE, FALSE, $5)
		ON CONFLICT ON CONSTRAINT linked_issues_pull_request_issue_key
		DO UPDATE SET explicit = TRUE, updated_at = statement_timestamp()`,
		newPullRequestIdentifier(), input.PullRequestID, input.IssueRepositoryID,
		input.IssueNumber, nullableString(input.ActorID)); err != nil {
		return LinkedIssue{}, fmt.Errorf("link issue: %w", err)
	}
	link, err := scanLinkedIssue(tx.QueryRowContext(ctx, `SELECT `+linkedIssueColumns+linkedIssueJoins+`
		WHERE link.pull_request_id = $1 AND link.issue_repository_id = $2 AND link.issue_number = $3`,
		input.PullRequestID, input.IssueRepositoryID, input.IssueNumber))
	if err != nil {
		return LinkedIssue{}, fmt.Errorf("read linked issue: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return LinkedIssue{}, fmt.Errorf("commit link issue: %w", err)
	}
	return link, nil
}

// UnlinkIssue withdraws the explicit mark. It reports not-found when
// there is no explicit link to withdraw, including when only a body
// keyword names the issue.
func (s *PostgresStore) UnlinkIssue(ctx context.Context, input StoreLinkIssue) error {
	if s == nil || s.db == nil {
		return errLinkedIssuesNotConfigured
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin unlink issue: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// An explicit-only row is deleted; a row the body also names keeps
	// its body marks. Deleting first keeps the mark check constraint
	// satisfied, as in syncLinkedIssuesTx.
	var affected int64
	for _, statement := range []string{`
		DELETE FROM linked_issues AS link
		WHERE link.pull_request_id = $1 AND link.issue_repository_id = $2
		  AND link.issue_number = $3 AND link.explicit
		  AND NOT link.closing_keyword AND NOT link.referenced`, `
		UPDATE linked_issues AS link
		SET explicit = FALSE, updated_at = statement_timestamp()
		WHERE link.pull_request_id = $1 AND link.issue_repository_id = $2
		  AND link.issue_number = $3 AND link.explicit`,
	} {
		result, err := tx.ExecContext(ctx, statement,
			input.PullRequestID, input.IssueRepositoryID, input.IssueNumber)
		if err != nil {
			return fmt.Errorf("unlink issue: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("unlink issue: %w", err)
		}
		affected += changed
	}
	if affected == 0 {
		return ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit unlink issue: %w", err)
	}
	return nil
}

// closedLinkedIssue names one issue a merge closed, for the merge audit
// detail.
type closedLinkedIssue struct {
	RepositoryID string
	Number       int64
}

// closeLinkedIssuesTx applies closing inside the merge-recording
// transaction, so the merge, the closures, and their audit records
// commit or roll back together. A failure leaves the merge journal
// pending for reconciliation rather than recording a merge whose
// closures were lost.
//
// Closing applies only when the base branch is the repository's default
// branch at merge time. A cross-repository issue closes only when the
// merging actor currently holds write access there; read access, no
// access, and an archived repository all leave the link recorded
// without a state change, exactly as issues.ApplyClosingReferences
// treats a denied target.
func (s *PostgresStore) closeLinkedIssuesTx(ctx context.Context, tx *sql.Tx, access AccessService, pr PullRequest, attempt MergeAttempt) ([]closedLinkedIssue, error) {
	// Re-derive the same-repository body marks from the locked body.
	// This covers pull requests written before linked issues existed
	// and any body whose qualified references could not be resolved
	// when it was saved; the current body is the authority for what it
	// names in its own repository. Qualified marks are left as
	// recorded, because resolving them here would need an owner lookup
	// the merge transaction does not have.
	var sameRepository []LinkedTarget
	for _, ref := range references.Extract(pr.Body) {
		if ref.SameRepository() {
			sameRepository = append(sameRepository, LinkedTarget{
				RepositoryID: pr.RepositoryID, Number: ref.Number, Closing: ref.Closing,
			})
		}
	}
	if len(sameRepository) > 0 {
		if err := upsertBodyMarksTx(ctx, tx, pr, attempt.ActorID, sameRepository); err != nil {
			return nil, err
		}
	}

	var defaultBranch string
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(repository.default_branch, '') AS default_branch
		FROM repositories AS repository WHERE repository.id = $1`, pr.RepositoryID).Scan(&defaultBranch); err != nil {
		return nil, fmt.Errorf("read default branch for closing: %w", err)
	}
	baseBranch, err := branchName(pr.BaseRef, "")
	if err != nil {
		return nil, err
	}
	if defaultBranch == "" || baseBranch != strings.TrimPrefix(defaultBranch, "refs/heads/") {
		return nil, nil
	}
	if attempt.ActorID == "" || access == nil {
		return nil, nil
	}
	actor := repository.User(attempt.ActorID, attempt.ActorKind == audit.ActorAdmin)

	rows, err := tx.QueryContext(ctx, `
		SELECT link.id AS linked_issue_id,
		       link.issue_repository_id AS linked_issue_repository_id,
		       link.issue_number AS linked_issue_number
		FROM linked_issues AS link
		WHERE link.pull_request_id = $1
		  AND (link.explicit OR link.closing_keyword)
		  AND link.closed_at IS NULL
		ORDER BY link.issue_repository_id, link.issue_number
		FOR UPDATE OF link`, pr.ID)
	if err != nil {
		return nil, fmt.Errorf("read linked issues to close: %w", err)
	}
	type pending struct {
		id, repositoryID string
		number           int64
	}
	var links []pending
	for rows.Next() {
		var link pending
		if err := rows.Scan(&link.id, &link.repositoryID, &link.number); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("read linked issue to close: %w", err)
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	var closed []closedLinkedIssue
	for _, link := range links {
		if _, _, err := access.Require(ctx, actor, link.repositoryID, repository.LevelWrite); err != nil {
			if errors.Is(err, repository.ErrNotFound) || errors.Is(err, repository.ErrForbidden) ||
				errors.Is(err, repository.ErrArchived) {
				continue
			}
			return nil, err
		}
		var issueID string
		err := tx.QueryRowContext(ctx, `
			UPDATE issues AS issue
			SET state = 'closed', closed_at = $3, closed_by = $4,
			    version = version + 1, updated_at = statement_timestamp()
			WHERE issue.repository_id = $1 AND issue.number = $2 AND issue.state = 'open'
			RETURNING issue.id AS issue_id`,
			link.repositoryID, link.number, attempt.MergedAt, attempt.ActorID).Scan(&issueID)
		if errors.Is(err, sql.ErrNoRows) {
			// Already closed, deleted, not yet created, or the number
			// belongs to a pull request. None of those is a close by
			// this merge, so the link's closed_at stays null.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("close linked issue: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE linked_issues SET closed_at = $2, updated_at = statement_timestamp()
			WHERE id = $1`, link.id, attempt.MergedAt); err != nil {
			return nil, fmt.Errorf("mark linked issue closed: %w", err)
		}
		event := audit.Event{
			Action: audit.ActionIssueClosed, ActorID: attempt.ActorID, ActorKind: attempt.ActorKind,
			ScopeType: audit.ScopeIssue, ScopeID: issueID,
			SubjectType: audit.SubjectIssue, SubjectID: issueID,
			SourceAddress: attempt.Request.SourceAddress, UserAgent: attempt.Request.UserAgent,
			Detail: map[string]any{
				"state":         audit.Change{From: "open", To: "closed"},
				"repository_id": link.repositoryID,
				"number":        link.number,
				"closed_by_pull_request": map[string]any{
					"id": pr.ID, "repository_id": pr.RepositoryID, "number": pr.Number,
				},
			},
		}
		eventID, err := audit.RecordWithID(ctx, tx, event)
		if err != nil {
			return nil, fmt.Errorf("record linked issue closure: %w", err)
		}
		if s.notifications != nil {
			if err := s.notifications.FanOut(ctx, tx, notifications.Event{
				ID: eventID, IssueID: issueID, ActorID: attempt.ActorID, Action: event.Action,
			}); err != nil {
				return nil, err
			}
		}
		closed = append(closed, closedLinkedIssue{RepositoryID: link.repositoryID, Number: link.number})
	}
	return closed, nil
}

// upsertBodyMarksTx records body marks without withdrawing any, for the
// merge-time same-repository re-derivation.
func upsertBodyMarksTx(ctx context.Context, tx *sql.Tx, pr PullRequest, actorID string, targets []LinkedTarget) error {
	for _, target := range dedupeTargets(targets) {
		if target.RepositoryID == pr.RepositoryID && target.Number == pr.Number {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO linked_issues
				(id, pull_request_id, issue_repository_id, issue_number,
				 explicit, closing_keyword, referenced, created_by)
			VALUES ($1, $2, $3, $4, FALSE, $5, TRUE, $6)
			ON CONFLICT ON CONSTRAINT linked_issues_pull_request_issue_key
			DO UPDATE SET closing_keyword = linked_issues.closing_keyword OR EXCLUDED.closing_keyword,
			              referenced = TRUE,
			              updated_at = statement_timestamp()`,
			newPullRequestIdentifier(), pr.ID, target.RepositoryID, target.Number,
			target.Closing, nullableString(actorID)); err != nil {
			return fmt.Errorf("record linked issue from body at merge: %w", err)
		}
	}
	return nil
}
