package pullrequest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

var _ mergeAutomationStore = (*PostgresStore)(nil)

// scheduledMergeColumns is the shared projection for listing and for
// returning a just-written action. Queue rows carry their pinned base;
// auto-merge rows report their disabled flag instead.
const scheduledMergeColumns = `
	key_id, is_queue, pull_request_id, repository_id, storage_id, number,
	requested_by, username, email, is_admin, method, base_ref, base_oid, disabled`

const scheduledMergeQueueSelect = `
	SELECT q.id AS key_id, TRUE AS is_queue, q.pull_request_id,
	       q.repository_id, r.storage_id, pr.number,
	       COALESCE(q.requested_by::text, '') AS requested_by, COALESCE(u.username, '') AS username,
	       COALESCE(u.email, '') AS email, COALESCE(u.is_admin, FALSE) AS is_admin,
	       q.method, q.base_ref, q.base_oid, FALSE AS disabled,
	       q.position AS sort_position, q.created_at AS sort_created_at
	FROM merge_queue_entries q
	JOIN pull_requests pr ON pr.id = q.pull_request_id
	JOIN repositories r ON r.id = q.repository_id
	LEFT JOIN users u ON u.id = q.requested_by`

const scheduledMergeAutoSelect = `
	SELECT a.id AS key_id, FALSE AS is_queue, a.pull_request_id,
	       pr.repository_id, r.storage_id, pr.number,
	       COALESCE(a.requested_by::text, '') AS requested_by, COALESCE(u.username, '') AS username,
	       COALESCE(u.email, '') AS email, COALESCE(u.is_admin, FALSE) AS is_admin,
	       a.method, '' AS base_ref, '' AS base_oid, NOT a.is_enabled AS disabled,
	       0 AS sort_position, a.created_at AS sort_created_at
	FROM auto_merge_requests a
	JOIN pull_requests pr ON pr.id = a.pull_request_id
	JOIN repositories r ON r.id = pr.repository_id
	LEFT JOIN users u ON u.id = a.requested_by`

func scanScheduledMerge(row interface{ Scan(...any) error }, withSort bool) (scheduledMerge, error) {
	var (
		entry    scheduledMerge
		actorID  string
		isAdmin  bool
		position int64
		created  sql.NullTime
	)
	targets := []any{
		&entry.key.ID, &entry.key.Queue, &entry.pullRequestID, &entry.repositoryID,
		&entry.storageID, &entry.number, &actorID, &entry.username, &entry.email,
		&isAdmin, &entry.method, &entry.baseRef, &entry.baseOID, &entry.disabled,
	}
	if withSort {
		targets = append(targets, &position, &created)
	}
	if err := row.Scan(targets...); err != nil {
		return scheduledMerge{}, err
	}
	if actorID != "" {
		entry.actor = repository.User(actorID, isAdmin)
	}
	return entry, nil
}

func (s *PostgresStore) addScheduledMerge(ctx context.Context, pr PullRequest, key scheduledMergeKey, method MergeMethod, actorID string, event audit.Event) (scheduledMerge, error) {
	if s == nil || s.db == nil {
		return scheduledMerge{}, errMergeAutomationStore
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return scheduledMerge{}, fmt.Errorf("begin scheduled merge: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Serialize with lifecycle writes and merge publication on the pull
	// request row, and re-check mergeability under that lock: the service
	// checked a snapshot that may already be stale.
	locked, err := lockPullRequestForMerge(ctx, tx, pr.RepositoryID, pr.Number)
	if err != nil {
		return scheduledMerge{}, err
	}
	if locked.ID != pr.ID {
		return scheduledMerge{}, ErrNotFound
	}
	if err := locked.Mergeable(); err != nil {
		return scheduledMerge{}, err
	}

	inserted := true
	if key.Queue {
		var id string
		err := tx.QueryRowContext(ctx, `
			INSERT INTO merge_queue_entries
				(id, repository_id, pull_request_id, requested_by, method, base_ref, base_oid)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (pull_request_id) DO NOTHING
			RETURNING id`,
			key.ID, locked.RepositoryID, locked.ID, nullableString(actorID), method,
			locked.BaseRef, locked.ResolvedBaseOID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			// Already queued: keep the original entry and its place, and
			// write no second audit record.
			inserted = false
		} else if err != nil {
			return scheduledMerge{}, fmt.Errorf("enqueue merge: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO auto_merge_requests (id, pull_request_id, requested_by, method, is_enabled)
			VALUES ($1, $2, $3, $4, TRUE)
			ON CONFLICT (pull_request_id) DO UPDATE
			SET id = EXCLUDED.id, requested_by = EXCLUDED.requested_by,
			    method = EXCLUDED.method, is_enabled = TRUE,
			    created_at = statement_timestamp()`,
			key.ID, locked.ID, nullableString(actorID), method); err != nil {
			return scheduledMerge{}, fmt.Errorf("enable auto-merge: %w", err)
		}
	}
	if inserted {
		if err := recordEvent(ctx, tx, event); err != nil {
			return scheduledMerge{}, err
		}
	}

	query := scheduledMergeAutoSelect + ` WHERE a.pull_request_id = $1`
	if key.Queue {
		query = scheduledMergeQueueSelect + ` WHERE q.pull_request_id = $1`
	}
	entry, err := scanScheduledMerge(tx.QueryRowContext(ctx, query, locked.ID), true)
	if err != nil {
		return scheduledMerge{}, fmt.Errorf("read scheduled merge: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return scheduledMerge{}, fmt.Errorf("commit scheduled merge: %w", err)
	}
	return entry, nil
}

func (s *PostgresStore) disableAutoMerge(ctx context.Context, repositoryID string, number int64, event audit.Event) error {
	if s == nil || s.db == nil {
		return errMergeAutomationStore
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin auto-merge disable: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// The row lock serializes with the publication guard: either the
	// disable lands first and publication refuses, or publication commits
	// first, the pull request is merged, and this update matches nothing.
	var id string
	err = tx.QueryRowContext(ctx, `
		UPDATE auto_merge_requests a SET is_enabled = FALSE
		FROM pull_requests pr
		WHERE pr.id = a.pull_request_id AND pr.repository_id = $1 AND pr.number = $2
		  AND a.is_enabled AND pr.state = 'open'
		RETURNING a.id`, repositoryID, number).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return tx.Commit() // No enabled intent: disabling is a no-op.
	}
	if err != nil {
		return fmt.Errorf("disable auto-merge: %w", err)
	}
	event.SubjectID = id
	if err := recordEvent(ctx, tx, event); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit auto-merge disable: %w", err)
	}
	return nil
}

func (s *PostgresStore) listScheduledMerges(ctx context.Context) ([]scheduledMerge, error) {
	if s == nil || s.db == nil {
		return nil, errMergeAutomationStore
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+scheduledMergeColumns+`, sort_position, sort_created_at FROM (
			`+scheduledMergeQueueSelect+`
			UNION ALL
			`+scheduledMergeAutoSelect+`
		) scheduled
		ORDER BY is_queue DESC, repository_id, sort_position, sort_created_at, key_id`)
	if err != nil {
		return nil, fmt.Errorf("list scheduled merges: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var entries []scheduledMerge
	for rows.Next() {
		entry, err := scanScheduledMerge(rows, true)
		if err != nil {
			return nil, fmt.Errorf("read scheduled merge: %w", err)
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list scheduled merges: %w", err)
	}
	return entries, nil
}

func (s *PostgresStore) finishScheduledMerge(ctx context.Context, entry scheduledMerge, reason string) error {
	if s == nil || s.db == nil {
		return errMergeAutomationStore
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin scheduled merge finish: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	table := "auto_merge_requests"
	if entry.key.Queue {
		table = "merge_queue_entries"
	}
	var id string
	err = tx.QueryRowContext(ctx,
		`DELETE FROM `+table+` WHERE id = $1 AND pull_request_id = $2 RETURNING id`,
		entry.key.ID, entry.pullRequestID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		// Replaced or already finished by another pass: no duplicate record.
		return tx.Commit()
	}
	if err != nil {
		return fmt.Errorf("finish scheduled merge: %w", err)
	}
	if reason != finishDisabled {
		// A disabled intent already has its audit record from the disable;
		// every other ending is recorded here with its reason.
		action, subject := audit.ActionAutoMergeDisabled, audit.SubjectAutoMerge
		if entry.key.Queue {
			action, subject = audit.ActionMergeQueueEntryRemoved, audit.SubjectMergeQueueEntry
		}
		if err := recordEvent(ctx, tx, audit.Event{
			Action: action, ActorKind: audit.ActorSystem,
			ScopeType: audit.ScopeRepository, ScopeID: entry.repositoryID,
			SubjectType: subject, SubjectID: entry.key.ID,
			Detail: map[string]any{
				"pull_request_id": entry.pullRequestID, "number": entry.number, "reason": reason,
			},
		}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit scheduled merge finish: %w", err)
	}
	return nil
}

// scheduledMergeActive reports whether the journaled attempt's intent or
// queue entry is still the live one, locking its row for the rest of the
// publication transaction so a concurrent disable waits for the outcome.
func scheduledMergeActive(ctx context.Context, tx *sql.Tx, pullRequestID string, key scheduledMergeKey) (bool, error) {
	if key.Queue {
		var id string
		err := tx.QueryRowContext(ctx, `
			SELECT id FROM merge_queue_entries
			WHERE id = $1 AND pull_request_id = $2 FOR UPDATE`, key.ID, pullRequestID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("check merge queue entry: %w", err)
		}
		return true, nil
	}
	var enabled bool
	err := tx.QueryRowContext(ctx, `
		SELECT is_enabled FROM auto_merge_requests
		WHERE id = $1 AND pull_request_id = $2 FOR UPDATE`, key.ID, pullRequestID).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check auto-merge intent: %w", err)
	}
	return enabled, nil
}
