// Package assignees owns issue assignment storage, the eligibility rule, and
// the cleanup that runs when the access behind an assignment is revoked.
//
// It is a leaf package on purpose. The revocation paths live in
// `internal/repository` (direct collaborator removal, repository transfer)
// and `internal/organizations` (organization and team membership, team
// grants, team deletion and reparenting), and `internal/issues` imports
// `internal/repository` — so the cleanup cannot live in `internal/issues`
// without an import cycle. Every one of those paths runs its mutation in a
// transaction; this package provides the one prune operation they all call
// inside that transaction, so an assignment and the access behind it can
// never disagree after a commit.
//
// # The eligibility rule (maintainer decision, stricter than the parity line)
//
// The parity checklist says assignees are "limited to users with current read
// access". The decision taken for W2.5b narrows it: only an account with an
// **explicit** grant may be assigned —
//
//   - the repository owner (personal repositories),
//   - a direct collaborator (including an accepted outside collaborator,
//     which is stored as one),
//   - an organization member, for an organization-owned repository,
//   - a member of a team granted the repository, including a child team
//     inheriting its parent team's grant,
//   - any of the above inherited through a fork's upstream chain, which is
//     how the permission service already resolves a private fork.
//
// A stranger who can read a **public** repository is not assignable, and
// neither is an instance administrator by virtue of oversight alone: neither
// holds an explicit grant on the repository. The account must also be active.
//
// The predicate below mirrors the explicit half of
// `repository.Service.levelForExplicit` in SQL, because eligibility has to be
// decided inside the assigning and revoking transactions — a Go-side check
// followed by a write would race the revocation it is trying to respect. If
// the permission model gains a new explicit source, this predicate gains it
// too; the two are one rule stated in two places, and the tests in
// `internal/issues` assert the matrix against both.
//
// # Revocation
//
// Prune deletes every assignment in its scope whose assignee is no longer
// eligible and writes one `issue.unassigned` record per deletion, in the
// caller's transaction. Restoring access afterwards does not restore the
// assignment: the row is gone, and re-assignment is a fresh recorded act.
package assignees

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identifier"
)

// MaxAssignees bounds how many accounts one issue may be assigned to. It
// matches the issue-template metadata bound (`issuetemplates.MaxAssignees`),
// so a template can never suggest more assignees than an issue may carry.
const MaxAssignees = 10

var (
	// ErrIneligible reports an account that holds no explicit grant on the
	// repository — a public-repository stranger, an account with no access,
	// a disabled account, or one that does not exist. The cases are one
	// error: which of them applies is not the assigner's business to learn
	// beyond "this account cannot be assigned here".
	ErrIneligible = errors.New("only collaborators, team members, and organization members may be assigned")
	// ErrTooMany reports an issue already carrying MaxAssignees assignees.
	ErrTooMany = errors.New("an issue may have at most 10 assignees")
	// ErrNotAssigned reports removing an assignment that does not exist.
	ErrNotAssigned = errors.New("that account is not assigned to this issue")
	// ErrIssueNotFound reports the issue disappearing under the caller.
	ErrIssueNotFound = errors.New("the issue does not exist")
)

// Assignee is one account assigned to an issue.
type Assignee struct {
	UserID     string
	Username   string
	AssignedBy string
	CreatedAt  time.Time
}

// eligiblePredicate is the SQL form of the eligibility rule for a repository
// expression and a user expression. Both expressions are internal column
// references or bound parameters chosen by this package, never request data.
//
// The repository chain walks `upstream_id` so a fork inherits its upstream's
// explicit grants exactly as the permission service resolves them; the path
// array makes malformed cyclic fork metadata harmless, as it does there. The
// team chain walks from the teams the account belongs to up to their parents,
// because a child team inherits its parent team's repository grants
// (`organizations.EffectiveTeamLevel`). Public visibility appears nowhere:
// that absence is the maintainer's stricter rule.
func eligiblePredicate(repositoryExpr, userExpr string) string {
	return `EXISTS (
		WITH RECURSIVE repo_chain AS (
			SELECT r.id AS chain_id, r.owner_id AS chain_owner_id,
			       r.organization_id AS chain_organization_id,
			       r.upstream_id AS chain_upstream_id, ARRAY[r.id] AS chain_path
			FROM repositories AS r WHERE r.id = ` + repositoryExpr + `
			UNION ALL
			SELECT upstream.id AS chain_id, upstream.owner_id AS chain_owner_id,
			       upstream.organization_id AS chain_organization_id,
			       upstream.upstream_id AS chain_upstream_id,
			       chain.chain_path || upstream.id AS chain_path
			FROM repositories AS upstream
			JOIN repo_chain AS chain ON chain.chain_upstream_id = upstream.id
			WHERE NOT upstream.id = ANY(chain.chain_path)
		)
		SELECT 1 FROM repo_chain AS chain
		WHERE (chain.chain_organization_id IS NULL AND chain.chain_owner_id = ` + userExpr + `)
		   OR EXISTS (SELECT 1 FROM organization_members AS member
		              WHERE member.organization_id = chain.chain_organization_id
		                AND member.user_id = ` + userExpr + `)
		   OR EXISTS (SELECT 1 FROM repository_collaborators AS collaborator
		              WHERE collaborator.repository_id = chain.chain_id
		                AND collaborator.user_id = ` + userExpr + `)
		   OR EXISTS (
			WITH RECURSIVE team_chain AS (
				SELECT team.id AS team_id, team.parent_team_id AS team_parent_id,
				       ARRAY[team.id] AS team_path
				FROM teams AS team
				JOIN team_members AS team_member ON team_member.team_id = team.id
				WHERE team.organization_id = chain.chain_organization_id
				  AND team_member.user_id = ` + userExpr + `
				UNION ALL
				SELECT parent.id AS team_id, parent.parent_team_id AS team_parent_id,
				       child.team_path || parent.id AS team_path
				FROM teams AS parent
				JOIN team_chain AS child ON child.team_parent_id = parent.id
				WHERE NOT parent.id = ANY(child.team_path)
			)
			SELECT 1 FROM team_repository_grants AS grant_row
			JOIN team_chain AS team_chain_row ON team_chain_row.team_id = grant_row.team_id
			WHERE grant_row.repository_id = chain.chain_id
		   )
	) AND EXISTS (SELECT 1 FROM users AS account
	              WHERE account.id = ` + userExpr + ` AND account.status = 'active')`
}

// AssignInput is one assignment inside a caller's transaction. Event carries
// the actor and request context; this package sets its action, scope,
// subject, and detail so every assignment record has the same shape.
type AssignInput struct {
	IssueID      string
	RepositoryID string
	UserID       string
	Event        audit.Event
}

// AssignTx assigns one account, reporting whether the assignment is new and
// the identifier of the record it wrote, which a notification fan-out uses
// to tell one assignment of an account from a later re-assignment.
//
// Assigning an account that is already assigned is a no-op that writes no
// record — the result is a state, not an event, the same idempotence label
// attachment has. An ineligible account is refused with ErrIneligible and an
// issue at the cap with ErrTooMany; in both cases nothing is written.
//
// The issue row is locked first and the repository row shared-locked second.
// Prune takes repository rows exclusively, so an assignment either commits
// before a concurrent revocation's prune (which then sees and removes it) or
// waits for the revocation and re-reads eligibility without the revoked
// grant. The issue lock is also what serializes the cap check.
func AssignTx(ctx context.Context, tx *sql.Tx, input AssignInput) (Assignee, bool, string, error) {
	if err := lockIssueAndRepository(ctx, tx, input.IssueID, input.RepositoryID); err != nil {
		return Assignee{}, false, "", err
	}

	existing, found, err := findTx(ctx, tx, input.IssueID, input.UserID)
	if err != nil {
		return Assignee{}, false, "", err
	}
	if found {
		return existing, false, "", nil
	}

	var count int
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM issue_assignees WHERE issue_id = $1`, input.IssueID).Scan(&count); err != nil {
		return Assignee{}, false, "", fmt.Errorf("count the assignees: %w", err)
	}
	if count >= MaxAssignees {
		return Assignee{}, false, "", ErrTooMany
	}

	var createdAt time.Time
	err = tx.QueryRowContext(ctx, `
		INSERT INTO issue_assignees (issue_id, user_id, assigned_by)
		SELECT $1, $2, NULLIF($3, '')::uuid
		WHERE `+eligiblePredicate("$4::uuid", "$2::uuid")+`
		RETURNING created_at`,
		input.IssueID, input.UserID, input.Event.ActorID, input.RepositoryID).Scan(&createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Assignee{}, false, "", ErrIneligible
	}
	if err != nil {
		return Assignee{}, false, "", fmt.Errorf("assign the issue: %w", err)
	}

	assignee, _, err := findTx(ctx, tx, input.IssueID, input.UserID)
	if err != nil {
		return Assignee{}, false, "", err
	}
	assignee.CreatedAt = createdAt
	eventID, err := record(ctx, tx, input.Event, audit.ActionIssueAssigned, input.IssueID, assignee, input.RepositoryID, "")
	if err != nil {
		return Assignee{}, false, "", err
	}
	return assignee, true, eventID, nil
}

// AssignByUsernameTx is the issue-template path: it resolves a username the
// template named and assigns the account when it is eligible.
//
// It never fails the caller for a bad suggestion. An unknown username, a
// disabled account, an ineligible account, and an issue already at the cap
// are all reported as "not assigned" with no error, because a template is
// repository content its author may have written before a collaborator left,
// and it must not block anybody from opening an issue. Only a database
// failure is an error.
func AssignByUsernameTx(ctx context.Context, tx *sql.Tx, issueID, repositoryID, username string, event audit.Event) (string, bool, error) {
	var userID string
	err := tx.QueryRowContext(ctx, `
		SELECT account.id AS account_id FROM users AS account
		WHERE account.username_folded = $1 AND account.status = 'active'`,
		identifier.Fold(username)).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("resolve a template assignee: %w", err)
	}
	_, inserted, _, err := AssignTx(ctx, tx, AssignInput{
		IssueID: issueID, RepositoryID: repositoryID, UserID: userID, Event: event,
	})
	if errors.Is(err, ErrIneligible) || errors.Is(err, ErrTooMany) {
		return "", false, nil
	}
	if err != nil || !inserted {
		return "", inserted, err
	}
	return userID, true, nil
}

// UnassignInput is one manual removal inside a caller's transaction.
type UnassignInput struct {
	IssueID      string
	RepositoryID string
	UserID       string
	Event        audit.Event
}

// UnassignTx removes one assignment, writing its record in the same
// transaction. Removing an assignment that does not exist is ErrNotAssigned
// rather than a silent success, so a caller that lost track of the state is
// told — the same choice label detachment makes.
func UnassignTx(ctx context.Context, tx *sql.Tx, input UnassignInput) error {
	if err := lockIssueAndRepository(ctx, tx, input.IssueID, input.RepositoryID); err != nil {
		return err
	}
	assignee, found, err := findTx(ctx, tx, input.IssueID, input.UserID)
	if err != nil {
		return err
	}
	if !found {
		return ErrNotAssigned
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM issue_assignees WHERE issue_id = $1 AND user_id = $2`,
		input.IssueID, input.UserID); err != nil {
		return fmt.Errorf("unassign the issue: %w", err)
	}
	_, err = record(ctx, tx, input.Event, audit.ActionIssueUnassigned, input.IssueID, assignee, input.RepositoryID, "manual")
	return err
}

// Querier is the read handle List needs; *sql.DB and *sql.Tx both satisfy it.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// List returns an issue's assignees, oldest assignment first with the
// username breaking ties, so the order is total.
func List(ctx context.Context, querier Querier, issueID string) ([]Assignee, error) {
	rows, err := querier.QueryContext(ctx, `
		SELECT assignment.user_id AS user_id, account.username AS username,
		       COALESCE(assignment.assigned_by::text, '') AS assigned_by,
		       assignment.created_at AS created_at
		FROM issue_assignees AS assignment
		JOIN users AS account ON account.id = assignment.user_id
		WHERE assignment.issue_id = $1
		ORDER BY assignment.created_at, account.username_folded`, issueID)
	if err != nil {
		return nil, fmt.Errorf("list the assignees: %w", err)
	}
	defer func() { _ = rows.Close() }()
	assignees := []Assignee{}
	for rows.Next() {
		var assignee Assignee
		if err := rows.Scan(&assignee.UserID, &assignee.Username, &assignee.AssignedBy, &assignee.CreatedAt); err != nil {
			return nil, fmt.Errorf("read an assignee: %w", err)
		}
		assignees = append(assignees, assignee)
	}
	return assignees, rows.Err()
}

// Scope bounds a prune. Exactly one of RepositoryID, OrganizationID, or
// IssueID names where to look; UserID optionally narrows to one account.
//
// A repository scope covers the repository and every fork below it, because
// a fork inherits explicit access from its upstream and revoking an upstream
// grant therefore reaches the fork's issues. An organization scope covers
// the organization's repositories and their forks, for the same reason.
type Scope struct {
	UserID         string
	RepositoryID   string
	OrganizationID string
	IssueID        string
}

// PruneTx removes every assignment in scope whose assignee no longer holds
// an explicit grant, writing one `issue.unassigned` record per removal with
// the given reason, and reports how many were removed.
//
// It runs inside the revoking operation's transaction, after the revocation
// itself, so eligibility is judged against the new state and the two changes
// commit or roll back together. The actor template supplies who revoked the
// access; the timeline therefore names the person whose action removed the
// assignment, not the assignee.
//
// Repository rows in scope are locked exclusively before the delete, which
// is the other half of the locking AssignTx describes: an assignment racing
// the revocation either lands first and is pruned here, or waits and is
// refused as ineligible.
func PruneTx(ctx context.Context, tx *sql.Tx, actor audit.Event, scope Scope, reason string) (int, error) {
	base, baseArg, err := scopeBase(scope)
	if err != nil {
		return 0, err
	}

	// Lock the scope's repositories in identifier order. The recursive CTE
	// expands the base set to every fork below it.
	lockRows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE scope_repositories AS (
			SELECT r.id AS repository_id, ARRAY[r.id] AS path
			FROM repositories AS r WHERE `+base+`
			UNION ALL
			SELECT fork.id AS repository_id, scope.path || fork.id AS path
			FROM repositories AS fork
			JOIN scope_repositories AS scope ON fork.upstream_id = scope.repository_id
			WHERE NOT fork.id = ANY(scope.path)
		)
		SELECT r.id AS repository_id FROM repositories AS r
		WHERE r.id IN (SELECT repository_id FROM scope_repositories)
		ORDER BY r.id FOR UPDATE OF r`, baseArg)
	if err != nil {
		return 0, fmt.Errorf("lock the repositories for assignment cleanup: %w", err)
	}
	for lockRows.Next() {
		var locked string
		if err := lockRows.Scan(&locked); err != nil {
			_ = lockRows.Close()
			return 0, fmt.Errorf("lock the repositories for assignment cleanup: %w", err)
		}
	}
	if err := lockRows.Err(); err != nil {
		_ = lockRows.Close()
		return 0, fmt.Errorf("lock the repositories for assignment cleanup: %w", err)
	}
	if err := lockRows.Close(); err != nil {
		return 0, err
	}

	rows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE scope_repositories AS (
			SELECT r.id AS repository_id, ARRAY[r.id] AS path
			FROM repositories AS r WHERE `+base+`
			UNION ALL
			SELECT fork.id AS repository_id, scope.path || fork.id AS path
			FROM repositories AS fork
			JOIN scope_repositories AS scope ON fork.upstream_id = scope.repository_id
			WHERE NOT fork.id = ANY(scope.path)
		), removed AS (
			DELETE FROM issue_assignees AS assignment
			USING issues AS issue
			WHERE issue.id = assignment.issue_id
			  AND issue.repository_id IN (SELECT repository_id FROM scope_repositories)
			  AND ($2 = '' OR assignment.user_id = $2::uuid)
			  AND ($3 = '' OR issue.id = $3::uuid)
			  AND NOT `+eligiblePredicate("issue.repository_id", "assignment.user_id")+`
			RETURNING assignment.issue_id AS issue_id,
			          assignment.user_id AS user_id,
			          issue.repository_id AS repository_id
		)
		SELECT removed.issue_id AS issue_id, removed.user_id AS user_id,
		       removed.repository_id AS repository_id, account.username AS username
		FROM removed
		JOIN users AS account ON account.id = removed.user_id
		ORDER BY removed.issue_id, account.username_folded`,
		baseArg, scope.UserID, scope.IssueID)
	if err != nil {
		return 0, fmt.Errorf("remove assignments whose access was revoked: %w", err)
	}
	type removal struct {
		issueID, repositoryID string
		assignee              Assignee
	}
	var removals []removal
	for rows.Next() {
		var entry removal
		if err := rows.Scan(&entry.issueID, &entry.assignee.UserID, &entry.repositoryID, &entry.assignee.Username); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("read a removed assignment: %w", err)
		}
		removals = append(removals, entry)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("remove assignments whose access was revoked: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	for _, entry := range removals {
		if _, err := record(ctx, tx, actor, audit.ActionIssueUnassigned, entry.issueID, entry.assignee, entry.repositoryID, reason); err != nil {
			return 0, err
		}
	}
	return len(removals), nil
}

// scopeBase renders the base repository set for a scope and its one bound
// argument. The fragments are chosen by this package, never by a caller.
func scopeBase(scope Scope) (string, string, error) {
	switch {
	case scope.IssueID != "":
		return `r.id IN (SELECT issue.repository_id FROM issues AS issue WHERE issue.id = $1::uuid)`, scope.IssueID, nil
	case scope.RepositoryID != "":
		return `r.id = $1::uuid`, scope.RepositoryID, nil
	case scope.OrganizationID != "":
		return `r.organization_id = $1::uuid`, scope.OrganizationID, nil
	default:
		return "", "", errors.New("an assignment prune needs a repository, organization, or issue scope")
	}
}

func lockIssueAndRepository(ctx context.Context, tx *sql.Tx, issueID, repositoryID string) error {
	var locked string
	err := tx.QueryRowContext(ctx,
		`SELECT issue.id AS issue_id FROM issues AS issue
		 WHERE issue.id = $1 AND issue.repository_id = $2 FOR UPDATE`,
		issueID, repositoryID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrIssueNotFound
	}
	if err != nil {
		return fmt.Errorf("lock the issue: %w", err)
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT repository.id AS repository_id FROM repositories AS repository
		 WHERE repository.id = $1 FOR SHARE`, repositoryID).Scan(&locked); err != nil {
		return fmt.Errorf("lock the repository: %w", err)
	}
	return nil
}

func findTx(ctx context.Context, tx *sql.Tx, issueID, userID string) (Assignee, bool, error) {
	var assignee Assignee
	err := tx.QueryRowContext(ctx, `
		SELECT assignment.user_id AS user_id, account.username AS username,
		       COALESCE(assignment.assigned_by::text, '') AS assigned_by,
		       assignment.created_at AS created_at
		FROM issue_assignees AS assignment
		JOIN users AS account ON account.id = assignment.user_id
		WHERE assignment.issue_id = $1 AND assignment.user_id = $2`,
		issueID, userID).Scan(&assignee.UserID, &assignee.Username, &assignee.AssignedBy, &assignee.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Assignee{}, false, nil
	}
	if err != nil {
		return Assignee{}, false, fmt.Errorf("read an assignee: %w", err)
	}
	return assignee, true, nil
}

// record writes one assignment record. The detail carries the assignee's
// username as well as the identifier because the timeline renders the name
// and the account may later be renamed or deleted; the identifier is what a
// query matches on.
func record(ctx context.Context, tx *sql.Tx, template audit.Event, action, issueID string, assignee Assignee, repositoryID, reason string) (string, error) {
	event := template
	event.Action = action
	event.ScopeType = audit.ScopeIssue
	event.ScopeID = issueID
	event.SubjectType = audit.SubjectAccount
	event.SubjectID = assignee.UserID
	event.Detail = map[string]any{
		"assignee_id":       assignee.UserID,
		"assignee_username": assignee.Username,
		"repository_id":     repositoryID,
	}
	if reason != "" {
		event.Detail["reason"] = reason
	}
	return audit.RecordWithID(ctx, tx, event)
}
