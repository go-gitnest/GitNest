package pullrequest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

var (
	_ ConflictStatusStore = (*PostgresStore)(nil)
	_ mergeabilityStore   = (*PostgresStore)(nil)
)

// enqueueMergeability records a pending computation for exactly this pair.
// It runs inside the transaction that creates the pull request or records a
// base/head update, so the unknown state and the new comparison commit
// together. Re-enqueueing the pair that is already computed keeps the
// result; any other pair resets to unknown with no paths carried over.
func enqueueMergeability(ctx context.Context, tx *sql.Tx, pullRequestID, baseOID, headOID string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO pull_request_mergeability (pull_request_id, state, base_oid, head_oid)
		VALUES ($1, 'unknown', $2, $3)
		ON CONFLICT (pull_request_id) DO UPDATE
		SET state = 'unknown', base_oid = EXCLUDED.base_oid, head_oid = EXCLUDED.head_oid,
		    conflicting_paths = '{}', conflicting_paths_truncated = FALSE,
		    computed_at = NULL, requested_at = statement_timestamp(),
		    updated_at = statement_timestamp()
		WHERE pull_request_mergeability.base_oid <> EXCLUDED.base_oid
		   OR pull_request_mergeability.head_oid <> EXCLUDED.head_oid`,
		pullRequestID, baseOID, headOID); err != nil {
		return fmt.Errorf("enqueue mergeability computation: %w", err)
	}
	return nil
}

// mergeabilityColumns is the shared projection for reading a stored status.
// Every computed expression carries an alias.
const mergeabilityColumns = `m.state AS state, m.base_oid AS base_oid, m.head_oid AS head_oid,
	to_json(m.conflicting_paths) AS conflicting_paths,
	m.conflicting_paths_truncated AS conflicting_paths_truncated,
	m.computed_at AS computed_at`

func scanMergeability(row interface{ Scan(...any) error }) (ConflictStatus, error) {
	var (
		status     ConflictStatus
		paths      []byte
		computedAt sql.NullTime
	)
	if err := row.Scan(&status.State, &status.BaseOID, &status.HeadOID, &paths,
		&status.ConflictingPathsTruncated, &computedAt); err != nil {
		return ConflictStatus{}, err
	}
	if len(paths) != 0 {
		if err := json.Unmarshal(paths, &status.ConflictingPaths); err != nil {
			return ConflictStatus{}, fmt.Errorf("read conflicting paths: %w", err)
		}
	}
	if computedAt.Valid {
		status.ComputedAt = computedAt.Time
	}
	return status, nil
}

// GetMergeability returns the stored status, or unknown when no computation
// has been enqueued for the pull request yet. Normalizing against the
// current pair is the caller's job; the stored pair travels with the result.
func (s *PostgresStore) GetMergeability(ctx context.Context, pullRequestID string) (ConflictStatus, error) {
	if s == nil || s.db == nil {
		return ConflictStatus{}, errMergeabilityStore
	}
	return loadMergeability(ctx, s.db, pullRequestID)
}

type mergeabilityQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func loadMergeability(ctx context.Context, queryer mergeabilityQueryer, pullRequestID string) (ConflictStatus, error) {
	status, err := scanMergeability(queryer.QueryRowContext(ctx, `
		SELECT `+mergeabilityColumns+`
		FROM pull_request_mergeability m
		WHERE m.pull_request_id = $1`, pullRequestID))
	if errors.Is(err, sql.ErrNoRows) {
		return ConflictStatus{State: ConflictUnknown}, nil
	}
	if err != nil {
		return ConflictStatus{}, fmt.Errorf("read mergeability: %w", err)
	}
	return status, nil
}

// loadMergeabilityForSnapshot reads the status inside a mergeability
// snapshot transaction and normalizes it against the pull request's current
// pair, so a stale or missing row reads as unknown for the current pair.
func loadMergeabilityForSnapshot(ctx context.Context, tx *sql.Tx, pullRequestID string) (ConflictStatus, error) {
	var (
		state, baseOID, headOID  sql.NullString
		paths                    []byte
		truncated                sql.NullBool
		computedAt               sql.NullTime
		currentBase, currentHead string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT m.state AS state, m.base_oid AS base_oid, m.head_oid AS head_oid,
		       to_json(m.conflicting_paths) AS conflicting_paths,
		       m.conflicting_paths_truncated AS conflicting_paths_truncated,
		       m.computed_at AS computed_at,
		       pr.resolved_base_oid AS current_base_oid,
		       pr.resolved_head_oid AS current_head_oid
		FROM pull_requests pr
		LEFT JOIN pull_request_mergeability m ON m.pull_request_id = pr.id
		WHERE pr.id = $1`, pullRequestID).Scan(
		&state, &baseOID, &headOID, &paths, &truncated, &computedAt, &currentBase, &currentHead)
	if errors.Is(err, sql.ErrNoRows) {
		return ConflictStatus{}, ErrNotFound
	}
	if err != nil {
		return ConflictStatus{}, fmt.Errorf("read mergeability for snapshot: %w", err)
	}
	status := ConflictStatus{
		State: ConflictState(state.String), BaseOID: baseOID.String, HeadOID: headOID.String,
		ConflictingPathsTruncated: truncated.Bool,
	}
	if len(paths) != 0 {
		if err := json.Unmarshal(paths, &status.ConflictingPaths); err != nil {
			return ConflictStatus{}, fmt.Errorf("read conflicting paths: %w", err)
		}
	}
	if computedAt.Valid {
		status.ComputedAt = computedAt.Time
	}
	return status.normalized(currentBase, currentHead), nil
}

func (s *PostgresStore) listPendingMergeability(ctx context.Context, limit int) ([]pendingMergeability, error) {
	if s == nil || s.db == nil {
		return nil, errMergeabilityStore
	}
	if limit <= 0 {
		limit = mergeabilityBatch
	}
	// The left join is the self-healing sweep: an open pull request with no
	// row, or a row computed for a pair it has since left, is pending even
	// if its enqueue was somehow missed. Drafts are included; their
	// conflict state is shown before they are ready.
	rows, err := s.db.QueryContext(ctx, `
		SELECT pr.id AS pull_request_id, pr.repository_id AS repository_id,
		       base_repo.storage_id AS base_storage_id,
		       head_repo.storage_id AS head_storage_id,
		       pr.number AS number,
		       pr.resolved_base_oid AS base_oid,
		       pr.resolved_head_oid AS head_oid,
		       COALESCE(m.requested_at, pr.created_at) AS requested_at
		FROM pull_requests pr
		JOIN repositories base_repo ON base_repo.id = pr.repository_id
		JOIN repositories head_repo ON head_repo.id = pr.head_repository_id
		LEFT JOIN pull_request_mergeability m ON m.pull_request_id = pr.id
		WHERE pr.state = 'open'
		  AND (m.pull_request_id IS NULL OR m.state = 'unknown'
		       OR m.base_oid <> pr.resolved_base_oid
		       OR m.head_oid <> pr.resolved_head_oid)
		ORDER BY requested_at, pull_request_id
		LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list pending mergeability: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var jobs []pendingMergeability
	for rows.Next() {
		var job pendingMergeability
		var requestedAt sql.NullTime
		if err := rows.Scan(&job.pullRequestID, &job.repositoryID, &job.baseStorageID,
			&job.headStorageID, &job.number, &job.baseOID, &job.headOID, &requestedAt); err != nil {
			return nil, fmt.Errorf("read pending mergeability: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list pending mergeability: %w", err)
	}
	return jobs, nil
}

// claimMergeability durably marks the job unknown for exactly this pair,
// but only while the pull request still names that pair. The EXISTS guard
// is what stops a worker holding a stale listing from overwriting the
// newer pair's job after a base/head update; the update's row lock
// serializes against that update's own enqueue.
func (s *PostgresStore) claimMergeability(ctx context.Context, job pendingMergeability) (bool, error) {
	if s == nil || s.db == nil {
		return false, errMergeabilityStore
	}
	var id string
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO pull_request_mergeability (pull_request_id, state, base_oid, head_oid)
		SELECT $1, 'unknown', $2, $3
		WHERE EXISTS (
			SELECT 1 FROM pull_requests
			WHERE id = $1 AND state = 'open'
			  AND resolved_base_oid = $2 AND resolved_head_oid = $3)
		ON CONFLICT (pull_request_id) DO UPDATE
		SET state = 'unknown', base_oid = EXCLUDED.base_oid, head_oid = EXCLUDED.head_oid,
		    conflicting_paths = '{}', conflicting_paths_truncated = FALSE,
		    computed_at = NULL, updated_at = statement_timestamp()
		WHERE pull_request_mergeability.base_oid <> EXCLUDED.base_oid
		   OR pull_request_mergeability.head_oid <> EXCLUDED.head_oid
		   OR pull_request_mergeability.state = 'unknown'
		RETURNING pull_request_id`, job.pullRequestID, job.baseOID, job.headOID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		// Either the pair moved before the claim, or the result for this
		// exact pair was already computed by another pass.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim mergeability computation: %w", err)
	}
	return true, nil
}

// recordMergeability stores the result only while the durable row still
// names the computed pair. If a base/head update enqueued a newer pair
// during the computation, this update matches nothing and the newer job
// owns the outcome.
func (s *PostgresStore) recordMergeability(ctx context.Context, job pendingMergeability, status ConflictStatus) error {
	if s == nil || s.db == nil {
		return errMergeabilityStore
	}
	paths := status.ConflictingPaths
	if paths == nil {
		paths = []string{}
	}
	if _, err := s.db.ExecContext(ctx, `
		UPDATE pull_request_mergeability
		SET state = $4, conflicting_paths = $5, conflicting_paths_truncated = $6,
		    computed_at = $7, updated_at = statement_timestamp()
		WHERE pull_request_id = $1 AND base_oid = $2 AND head_oid = $3 AND state = 'unknown'`,
		job.pullRequestID, job.baseOID, job.headOID, status.State, paths,
		status.ConflictingPathsTruncated, status.ComputedAt); err != nil {
		return fmt.Errorf("record mergeability: %w", err)
	}
	return nil
}
