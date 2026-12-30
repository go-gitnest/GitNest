package pullrequest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

var _ CheckRunStore = (*PostgresStore)(nil)

const checkRunReadColumns = `id, pull_request_id, name, head_oid, status, COALESCE(conclusion, ''),
	details_url, is_required, created_at, updated_at, summary, annotations`

func readCheckRun(row interface{ Scan(...any) error }) (CheckRun, error) {
	var run CheckRun
	var annotations []byte
	err := row.Scan(&run.ID, &run.PullRequestID, &run.Name, &run.HeadOID, &run.Status,
		&run.Conclusion, &run.DetailsURL, &run.Required, &run.CreatedAt, &run.UpdatedAt, &run.Summary, &annotations)
	if err == nil {
		err = json.Unmarshal(annotations, &run.Annotations)
	}
	return run, err
}

func (s *PostgresStore) UpsertCheckRun(ctx context.Context, input StoreCheckRun) (CheckRun, error) {
	if s == nil || s.db == nil {
		return CheckRun{}, errCheckRunStore
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CheckRun{}, fmt.Errorf("begin check run submission: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	run := input.Run
	var headOID string
	if err := tx.QueryRowContext(ctx, `SELECT resolved_head_oid FROM pull_requests WHERE id = $1 FOR NO KEY UPDATE`, run.PullRequestID).Scan(&headOID); errors.Is(err, sql.ErrNoRows) {
		return CheckRun{}, ErrNotFound
	} else if err != nil {
		return CheckRun{}, fmt.Errorf("lock pull request for check run: %w", err)
	} else if headOID != run.HeadOID {
		return CheckRun{}, ErrHeadRefMoved
	}
	run, err = readCheckRun(tx.QueryRowContext(ctx, `
		INSERT INTO check_runs (id, pull_request_id, name, head_oid, status, conclusion, details_url, is_required)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (pull_request_id, head_oid, name) DO UPDATE SET status = EXCLUDED.status,
			conclusion = EXCLUDED.conclusion, details_url = EXCLUDED.details_url,
			is_required = check_runs.is_required OR EXCLUDED.is_required, updated_at = statement_timestamp()
		RETURNING `+checkRunReadColumns,
		run.ID, run.PullRequestID, run.Name, run.HeadOID, run.Status,
		nullableString(string(run.Conclusion)), run.DetailsURL, run.Required))
	if err != nil {
		return CheckRun{}, fmt.Errorf("write check run: %w", err)
	}
	input.Event.SubjectID = run.ID
	if err := recordEvent(ctx, tx, input.Event); err != nil {
		return CheckRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return CheckRun{}, fmt.Errorf("commit check run submission: %w", err)
	}
	return run, nil
}

func (s *PostgresStore) ListCheckRuns(ctx context.Context, pullRequestID, headOID string) ([]CheckRun, error) {
	if s == nil || s.db == nil {
		return nil, errCheckRunStore
	}
	return listCheckRuns(ctx, s.db, pullRequestID, headOID)
}

func listCheckRuns(ctx context.Context, queryer reviewQueryer, pullRequestID, headOID string) ([]CheckRun, error) {
	rows, err := queryer.QueryContext(ctx, `SELECT `+checkRunReadColumns+` FROM (
		SELECT DISTINCT ON (c.name)
			c.id, p.id AS pull_request_id, c.name, c.head_oid, c.status,
			c.conclusion, c.details_url,
			bool_or(c.is_required) OVER (PARTITION BY c.name) AS is_required,
			c.summary, c.annotations, c.created_at, c.updated_at, c.workflow_completed_at
		FROM pull_requests p JOIN check_runs c ON c.pull_request_id = p.id
			OR (c.repository_id = p.repository_id AND c.head_repository_id = p.head_repository_id)
		WHERE p.id = $1 AND c.head_oid = $2
		ORDER BY c.name, (c.status = 'completed') DESC,
			COALESCE(c.workflow_completed_at, c.updated_at) DESC, c.id DESC
	) AS checks ORDER BY name`, pullRequestID, headOID)
	if err != nil {
		return nil, fmt.Errorf("list check runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	runs := make([]CheckRun, 0)
	for rows.Next() {
		run, err := readCheckRun(rows)
		if err != nil {
			return nil, fmt.Errorf("read check run: %w", err)
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list check runs: %w", err)
	}
	return runs, nil
}

func listRequiredCheckNames(ctx context.Context, queryer reviewQueryer, pullRequestID string) ([]string, error) {
	rows, err := queryer.QueryContext(ctx, `SELECT DISTINCT name FROM check_runs WHERE pull_request_id = $1 AND is_required ORDER BY name`, pullRequestID)
	if err != nil {
		return nil, fmt.Errorf("list required checks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	names := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("read required check: %w", err)
		}
		names = append(names, name)
	}
	return names, rows.Err()
}
