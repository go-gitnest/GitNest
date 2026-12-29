package pullrequest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/go-gitnest/GitNest/internal/audit"
)

// PostgresStore is the transactional lifecycle store.
type PostgresStore struct {
	db *sql.DB
}

func NewPostgresStore(db *sql.DB) *PostgresStore { return &PostgresStore{db: db} }

const pullRequestReadColumns = `pull_requests.id, pull_requests.repository_id,
	pull_requests.number, pull_requests.author_id, pull_requests.title,
	pull_requests.body, pull_requests.base_ref, pull_requests.head_repository_id,
	pull_requests.head_ref, pull_requests.resolved_base_oid,
	pull_requests.resolved_head_oid, pull_requests.merge_base_oid,
	pull_requests.state, pull_requests.draft, pull_requests.closed_at,
	pull_requests.closed_by, pull_requests.created_at, pull_requests.updated_at,
	pull_requests.version`

func readPullRequest(row interface{ Scan(...any) error }) (PullRequest, error) {
	var (
		pr                 PullRequest
		state              string
		authorID, closedBy sql.NullString
		closedAt           sql.NullTime
	)
	if err := row.Scan(
		&pr.ID, &pr.RepositoryID, &pr.Number, &authorID, &pr.Title, &pr.Body,
		&pr.BaseRef, &pr.HeadRepositoryID, &pr.HeadRef, &pr.ResolvedBaseOID,
		&pr.ResolvedHeadOID, &pr.MergeBaseOID, &state, &pr.Draft, &closedAt,
		&closedBy, &pr.CreatedAt, &pr.UpdatedAt, &pr.Version,
	); err != nil {
		return PullRequest{}, err
	}
	pr.AuthorID = authorID.String
	pr.ClosedBy = closedBy.String
	if closedAt.Valid {
		at := closedAt.Time
		pr.ClosedAt = &at
	}
	pr.State = State(state)
	pr.BaseOID = pr.ResolvedBaseOID
	pr.HeadOID = pr.ResolvedHeadOID
	pr.MergeBase = pr.MergeBaseOID
	return pr, nil
}

func (s *PostgresStore) Create(ctx context.Context, input StoreCreate) (PullRequest, error) {
	if s == nil || s.db == nil {
		return PullRequest{}, errors.New("pull-request store is not configured")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PullRequest{}, fmt.Errorf("begin pull-request create: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	counterRepository := input.NumberRepository
	if counterRepository == "" {
		counterRepository = input.RepositoryID
	}
	var number int64
	if err := tx.QueryRowContext(ctx, `
		UPDATE repositories SET next_issue_number = next_issue_number + 1
		WHERE id = $1
		RETURNING next_issue_number - 1`, counterRepository).Scan(&number); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PullRequest{}, ErrNotFound
		}
		return PullRequest{}, fmt.Errorf("allocate pull-request number: %w", err)
	}
	if input.Event.Detail == nil {
		input.Event.Detail = map[string]any{}
	}
	input.Event.Detail["number"] = number
	baseOID := input.Comparison.BaseOID
	headOID := input.Comparison.HeadOID
	mergeBaseOID := input.Comparison.MergeBaseOID
	if mergeBaseOID == "" {
		mergeBaseOID = input.Comparison.MergeBase
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO pull_requests (
			id, repository_id, number, author_id, title, body, base_ref,
			head_repository_id, head_ref, resolved_base_oid, resolved_head_oid,
			merge_base_oid, state, draft
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 'open', $13)`,
		input.ID, input.RepositoryID, number, nullableString(input.AuthorID), input.Title,
		input.Body, input.Comparison.BaseRef, input.Comparison.HeadRepositoryID,
		input.Comparison.HeadRef, baseOID, headOID, mergeBaseOID, input.Draft); err != nil {
		return PullRequest{}, fmt.Errorf("insert pull request: %w", err)
	}
	created, err := readPullRequest(tx.QueryRowContext(ctx,
		`SELECT `+pullRequestReadColumns+` FROM pull_requests WHERE pull_requests.id = $1`, input.ID))
	if err != nil {
		return PullRequest{}, fmt.Errorf("read inserted pull request: %w", err)
	}
	created.BaseRepositoryID = input.Comparison.BaseRepositoryID
	if err := recordEvent(ctx, tx, input.Event); err != nil {
		return PullRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return PullRequest{}, fmt.Errorf("commit pull-request create: %w", err)
	}
	return created, nil
}

func (s *PostgresStore) Get(ctx context.Context, repositoryID string, number int64) (PullRequest, error) {
	if s == nil || s.db == nil {
		return PullRequest{}, errors.New("pull-request store is not configured")
	}
	pr, err := readPullRequest(s.db.QueryRowContext(ctx,
		`SELECT `+pullRequestReadColumns+` FROM pull_requests WHERE pull_requests.repository_id = $1 AND pull_requests.number = $2`,
		repositoryID, number))
	if errors.Is(err, sql.ErrNoRows) {
		return PullRequest{}, ErrNotFound
	}
	if err != nil {
		return PullRequest{}, fmt.Errorf("read pull request: %w", err)
	}
	// The base repository is the owning repository. Keeping it explicit in the
	// projection makes comparison edits and callers independent of route names.
	pr.BaseRepositoryID = repositoryID
	return pr, nil
}

func (s *PostgresStore) List(ctx context.Context, query StoreList) (Page, error) {
	if s == nil || s.db == nil {
		return Page{}, errors.New("pull-request store is not configured")
	}
	limit := query.Limit
	if limit <= 0 {
		limit = DefaultPageSize
	}
	if limit > MaxPageSize {
		limit = MaxPageSize
	}
	args := []any{query.RepositoryID}
	statement := `SELECT ` + pullRequestReadColumns + ` FROM pull_requests WHERE repository_id = $1`
	if query.State != "" {
		statement += fmt.Sprintf(` AND state = $%d`, len(args)+1)
		args = append(args, string(query.State))
	}
	if query.AuthorID != "" {
		statement += fmt.Sprintf(` AND author_id = $%d`, len(args)+1)
		args = append(args, query.AuthorID)
	}
	if query.BaseRef != "" {
		statement += fmt.Sprintf(` AND base_ref = $%d`, len(args)+1)
		args = append(args, query.BaseRef)
	}
	if query.Before != nil {
		statement += fmt.Sprintf(` AND (created_at, id) < ($%d, $%d)`, len(args)+1, len(args)+2)
		args = append(args, query.Before.CreatedAt, query.Before.ID)
	}
	statement += fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT $%d`, len(args)+1)
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return Page{}, fmt.Errorf("list pull requests: %w", err)
	}
	defer func() { _ = rows.Close() }()
	page := Page{PullRequests: []PullRequest{}}
	for rows.Next() {
		pr, err := readPullRequest(rows)
		if err != nil {
			return Page{}, fmt.Errorf("read pull request: %w", err)
		}
		pr.BaseRepositoryID = query.RepositoryID
		page.PullRequests = append(page.PullRequests, pr)
	}
	if err := rows.Err(); err != nil {
		return Page{}, fmt.Errorf("list pull requests: %w", err)
	}
	if len(page.PullRequests) > limit {
		page.HasMore = true
		page.PullRequests = page.PullRequests[:limit]
		last := page.PullRequests[len(page.PullRequests)-1]
		cursor := SortKeyOf(last)
		page.Next = &cursor
	}
	return page, nil
}

func (s *PostgresStore) Edit(ctx context.Context, input StoreEdit) (PullRequest, error) {
	if s == nil || s.db == nil {
		return PullRequest{}, errors.New("pull-request store is not configured")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PullRequest{}, fmt.Errorf("begin pull-request edit: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	var query string
	var args []any
	if input.Comparison == nil {
		query = `UPDATE pull_requests SET title = $3, body = $4, version = version + 1, updated_at = NOW()
			WHERE repository_id = $1 AND number = $2 AND version = $5 RETURNING id`
		args = []any{input.RepositoryID, input.Number, input.Title, input.Body, input.ExpectedVersion}
	} else {
		c := input.Comparison
		query = `UPDATE pull_requests SET title = $3, body = $4, base_ref = $5,
			resolved_base_oid = $6, resolved_head_oid = $7, merge_base_oid = $8,
			version = version + 1, updated_at = NOW()
			WHERE repository_id = $1 AND number = $2 AND version = $9 RETURNING id`
		args = []any{input.RepositoryID, input.Number, input.Title, input.Body, c.BaseRef,
			c.BaseOID, c.HeadOID, c.MergeBaseOID, input.ExpectedVersion}
	}
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if _, getErr := s.Get(ctx, input.RepositoryID, input.Number); errors.Is(getErr, ErrNotFound) {
				return PullRequest{}, ErrNotFound
			}
			return PullRequest{}, ErrConflict
		}
		return PullRequest{}, fmt.Errorf("edit pull request: %w", err)
	}
	updated, err := readPullRequest(tx.QueryRowContext(ctx,
		`SELECT `+pullRequestReadColumns+` FROM pull_requests WHERE pull_requests.id = $1`, id))
	if err != nil {
		return PullRequest{}, fmt.Errorf("read edited pull request: %w", err)
	}
	updated.BaseRepositoryID = input.RepositoryID
	if err := tx.Commit(); err != nil {
		return PullRequest{}, fmt.Errorf("commit pull-request edit: %w", err)
	}
	return updated, nil
}

func (s *PostgresStore) SetState(ctx context.Context, input StoreSetState) (PullRequest, error) {
	if s == nil || s.db == nil {
		return PullRequest{}, errors.New("pull-request store is not configured")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PullRequest{}, fmt.Errorf("begin pull-request state change: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	closedBy := any(nil)
	if input.State == StateClosed {
		closedBy = nullableString(input.ActorID)
	}
	if err := tx.QueryRowContext(ctx, `
		UPDATE pull_requests
		SET state = $3, closed_at = CASE WHEN $3 = 'closed' THEN NOW() ELSE NULL END,
		    closed_by = $4, version = version + 1, updated_at = NOW()
		WHERE repository_id = $1 AND number = $2 AND state = $5
		RETURNING id`, input.RepositoryID, input.Number, string(input.State), closedBy, string(input.Expect)).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PullRequest{}, ErrAlreadyInState
		}
		return PullRequest{}, fmt.Errorf("set pull-request state: %w", err)
	}
	updated, err := readPullRequest(tx.QueryRowContext(ctx,
		`SELECT `+pullRequestReadColumns+` FROM pull_requests WHERE pull_requests.id = $1`, id))
	if err != nil {
		return PullRequest{}, fmt.Errorf("read state-changed pull request: %w", err)
	}
	updated.BaseRepositoryID = input.RepositoryID
	if err := recordEvent(ctx, tx, input.Event); err != nil {
		return PullRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return PullRequest{}, fmt.Errorf("commit pull-request state change: %w", err)
	}
	return updated, nil
}

func (s *PostgresStore) SetDraft(ctx context.Context, input StoreSetDraft) (PullRequest, error) {
	if s == nil || s.db == nil {
		return PullRequest{}, errors.New("pull-request store is not configured")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PullRequest{}, fmt.Errorf("begin pull-request draft change: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	if err := tx.QueryRowContext(ctx, `
		UPDATE pull_requests SET draft = $3, version = version + 1, updated_at = NOW()
		WHERE repository_id = $1 AND number = $2 AND draft = $4 RETURNING id`,
		input.RepositoryID, input.Number, input.Draft, input.Expect).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PullRequest{}, ErrAlreadyInState
		}
		return PullRequest{}, fmt.Errorf("set pull-request draft state: %w", err)
	}
	updated, err := readPullRequest(tx.QueryRowContext(ctx,
		`SELECT `+pullRequestReadColumns+` FROM pull_requests WHERE pull_requests.id = $1`, id))
	if err != nil {
		return PullRequest{}, fmt.Errorf("read draft-changed pull request: %w", err)
	}
	updated.BaseRepositoryID = input.RepositoryID
	if err := recordEvent(ctx, tx, input.Event); err != nil {
		return PullRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return PullRequest{}, fmt.Errorf("commit pull-request draft change: %w", err)
	}
	return updated, nil
}

func (s *PostgresStore) Timeline(ctx context.Context, pullRequestID string) ([]TimelineEvent, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("pull-request store is not configured")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT e.id, e.action, COALESCE(e.actor_id::text, ''), COALESCE(u.username, ''), e.created_at
		FROM audit_events e LEFT JOIN users u ON u.id = e.actor_id
		WHERE e.scope_type = 'pull_request' AND e.scope_id = $1
		ORDER BY e.created_at, e.id`, pullRequestID)
	if err != nil {
		return nil, fmt.Errorf("read pull-request timeline: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var events []TimelineEvent
	for rows.Next() {
		var event TimelineEvent
		if err := rows.Scan(&event.ID, &event.Action, &event.ActorID, &event.ActorName, &event.CreatedAt); err != nil {
			return nil, fmt.Errorf("read pull-request timeline event: %w", err)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func recordEvent(ctx context.Context, tx *sql.Tx, event audit.Event) error {
	if event.Action == "" {
		return nil
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return fmt.Errorf("record pull-request event: %w", err)
	}
	return nil
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}
