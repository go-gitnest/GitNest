package pullrequest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/notifications"
)

// PostgresStore is the transactional lifecycle store.
type PostgresStore struct {
	db            *sql.DB
	notifications *notifications.Service
}

func NewPostgresStore(db *sql.DB) *PostgresStore { return &PostgresStore{db: db} }

// WithNotifications enables inbox delivery for the issue closures a
// merge performs, in the merge transaction, mirroring the issue store.
// Without it a merge still closes linked issues and audits the closure;
// subscribers simply are not fanned out to.
func (s *PostgresStore) WithNotifications(service *notifications.Service) *PostgresStore {
	s.notifications = service
	return s
}

const pullRequestReadColumns = `pull_requests.id, pull_requests.repository_id,
	pull_requests.number, pull_requests.author_id, pull_requests.title,
	pull_requests.body, pull_requests.base_ref, pull_requests.head_repository_id,
	pull_requests.head_ref, pull_requests.resolved_base_oid,
	pull_requests.resolved_head_oid, pull_requests.merge_base_oid,
	pull_requests.state, pull_requests.draft, pull_requests.closed_at,
	pull_requests.closed_by, pull_requests.created_at, pull_requests.updated_at,
	pull_requests.version, COALESCE(pull_requests.current_diff_version_id::text, ''),
	pull_requests.merge_commit_oid, pull_requests.merged_at, pull_requests.merged_by,
	COALESCE(pull_requests.merge_method, ''), to_json(pull_requests.replayed_commit_oids),
	pull_requests.pending_merge IS NOT NULL`

func readPullRequest(row interface{ Scan(...any) error }) (PullRequest, error) {
	var (
		pr                 PullRequest
		state              string
		authorID, closedBy sql.NullString
		mergeOID, mergedBy sql.NullString
		closedAt, mergedAt sql.NullTime
		replayedOIDs       []byte
	)
	if err := row.Scan(
		&pr.ID, &pr.RepositoryID, &pr.Number, &authorID, &pr.Title, &pr.Body,
		&pr.BaseRef, &pr.HeadRepositoryID, &pr.HeadRef, &pr.ResolvedBaseOID,
		&pr.ResolvedHeadOID, &pr.MergeBaseOID, &state, &pr.Draft, &closedAt,
		&closedBy, &pr.CreatedAt, &pr.UpdatedAt, &pr.Version, &pr.DiffVersionID,
		&mergeOID, &mergedAt, &mergedBy, &pr.MergeMethod, &replayedOIDs, &pr.mergePending,
	); err != nil {
		return PullRequest{}, err
	}
	pr.BaseRepositoryID = pr.RepositoryID
	pr.AuthorID = authorID.String
	pr.ClosedBy = closedBy.String
	if closedAt.Valid {
		at := closedAt.Time
		pr.ClosedAt = &at
	}
	pr.MergeCommitOID = mergeOID.String
	pr.MergedBy = mergedBy.String
	if len(replayedOIDs) != 0 {
		if err := json.Unmarshal(replayedOIDs, &pr.ReplayedCommitOIDs); err != nil {
			return PullRequest{}, fmt.Errorf("read replayed commit IDs: %w", err)
		}
	}
	if mergedAt.Valid {
		at := mergedAt.Time
		pr.MergedAt = &at
	}
	pr.State = State(state)
	if pr.State == StateMerged && pr.MergeMethod == "" {
		pr.MergeMethod = MergeMethodCommit // W3.12 stored only the merge OID.
	}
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

	var number int64
	if err := tx.QueryRowContext(ctx, `
		UPDATE repositories SET next_issue_number = next_issue_number + 1
		WHERE id = $1
		RETURNING next_issue_number - 1`, input.RepositoryID).Scan(&number); err != nil {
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
	diffVersionID := newPullRequestIdentifier()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO pull_request_versions (id, pull_request_id, base_oid, head_oid, patch_fingerprint)
		VALUES ($1, $2, $3, $4, $5)`, diffVersionID, input.ID, baseOID, headOID,
		comparisonPatchFingerprint(input.Comparison)); err != nil {
		return PullRequest{}, fmt.Errorf("insert pull-request diff version: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pull_requests SET current_diff_version_id = $2 WHERE id = $1`, input.ID, diffVersionID); err != nil {
		return PullRequest{}, fmt.Errorf("set current pull-request diff version: %w", err)
	}
	// The conflict computation for the recorded pair is a durable job from
	// the moment the pull request exists; until the worker runs it, the
	// status reads unknown, never mergeable.
	if err := enqueueMergeability(ctx, tx, input.ID, baseOID, headOID); err != nil {
		return PullRequest{}, err
	}
	created, err := readPullRequest(tx.QueryRowContext(ctx,
		`SELECT `+pullRequestReadColumns+` FROM pull_requests WHERE pull_requests.id = $1`, input.ID))
	if err != nil {
		return PullRequest{}, fmt.Errorf("read inserted pull request: %w", err)
	}
	if err := loadDiffVersion(ctx, tx, &created.DiffVersionID, &created.CurrentDiffVersion); err != nil {
		return PullRequest{}, err
	}
	created.DiffVersion = created.CurrentDiffVersion
	if err := recordEvent(ctx, tx, input.Event); err != nil {
		return PullRequest{}, err
	}
	if err := enqueuePullRequestWebhook(ctx, tx, created, "opened", input.AuthorID); err != nil {
		return PullRequest{}, err
	}
	if err := syncLinkedIssuesTx(ctx, tx, created, input.AuthorID, input.LinkedIssues); err != nil {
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
	if err := loadDiffVersion(ctx, s.db, &pr.DiffVersionID, &pr.CurrentDiffVersion); err != nil {
		return PullRequest{}, err
	}
	pr.DiffVersion = pr.CurrentDiffVersion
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
		page.PullRequests = append(page.PullRequests, pr)
	}
	if err := rows.Err(); err != nil {
		return Page{}, fmt.Errorf("list pull requests: %w", err)
	}
	if err := rows.Close(); err != nil {
		return Page{}, fmt.Errorf("close pull requests: %w", err)
	}
	if len(page.PullRequests) > limit {
		page.HasMore = true
		page.PullRequests = page.PullRequests[:limit]
		last := page.PullRequests[len(page.PullRequests)-1]
		cursor := SortKeyOf(last)
		page.Next = &cursor
	}
	for index := range page.PullRequests {
		pr := &page.PullRequests[index]
		if err := loadDiffVersion(ctx, s.db, &pr.DiffVersionID, &pr.CurrentDiffVersion); err != nil {
			return Page{}, err
		}
		pr.DiffVersion = pr.CurrentDiffVersion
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
	var (
		id, currentDiffVersionID, currentBaseRef, currentHeadRepositoryID, currentHeadRef string
		currentHeadOID                                                                    string
		currentVersion                                                                    int
		state                                                                             State
		mergePending                                                                      bool
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT id, version, COALESCE(current_diff_version_id::text, ''), base_ref,
			head_repository_id, head_ref, resolved_head_oid, state, pending_merge IS NOT NULL
		FROM pull_requests WHERE repository_id = $1 AND number = $2 FOR UPDATE`,
		input.RepositoryID, input.Number).Scan(&id, &currentVersion, &currentDiffVersionID,
		&currentBaseRef, &currentHeadRepositoryID, &currentHeadRef, &currentHeadOID, &state, &mergePending); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PullRequest{}, ErrNotFound
		}
		return PullRequest{}, fmt.Errorf("lock pull request for edit: %w", err)
	}
	if currentVersion != input.ExpectedVersion {
		return PullRequest{}, ErrConflict
	}
	if mergePending {
		return PullRequest{}, ErrMergePending
	}
	if input.Comparison != nil && state == StateMerged {
		return PullRequest{}, ErrAlreadyMerged
	}

	if input.Comparison == nil {
		if _, err := tx.ExecContext(ctx, `UPDATE pull_requests
			SET title = $2, body = $3, version = version + 1, updated_at = NOW()
			WHERE id = $1 AND version = $4`, id, input.Title, input.Body, input.ExpectedVersion); err != nil {
			return PullRequest{}, fmt.Errorf("edit pull request: %w", err)
		}
	} else {
		c := *input.Comparison
		baseRef := c.BaseRef
		if baseRef == "" {
			baseRef = currentBaseRef
		}
		headRepositoryID := c.HeadRepositoryID
		if headRepositoryID == "" {
			headRepositoryID = currentHeadRepositoryID
		}
		headRef := c.HeadRef
		if headRef == "" {
			headRef = currentHeadRef
		}
		mergeBaseOID := c.MergeBaseOID
		if mergeBaseOID == "" {
			mergeBaseOID = c.MergeBase
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pull_requests
			SET title = $2, body = $3, base_ref = $4, head_repository_id = $5, head_ref = $6,
				resolved_base_oid = $7, resolved_head_oid = $8, merge_base_oid = $9,
				version = version + 1, updated_at = NOW()
			WHERE id = $1 AND version = $10`, id, input.Title, input.Body, baseRef,
			headRepositoryID, headRef, c.BaseOID, c.HeadOID, mergeBaseOID, input.ExpectedVersion); err != nil {
			return PullRequest{}, fmt.Errorf("edit pull request comparison: %w", err)
		}
		// A base or head update invalidates the previous pair's conflict
		// result in this same transaction: the status resets to unknown
		// for the new pair and the worker recomputes it as a durable job.
		if err := enqueueMergeability(ctx, tx, id, c.BaseOID, c.HeadOID); err != nil {
			return PullRequest{}, err
		}
		// A base-only update leaves approvals for the unchanged head intact.
		if c.HeadOID != currentHeadOID {
			if err := dismissStaleApprovals(ctx, tx, input.RepositoryID, id, currentHeadOID, c.HeadOID, input.ActorID, input.ActorKind); err != nil {
				return PullRequest{}, err
			}
		}

		var previous DiffVersion
		if currentDiffVersionID != "" {
			if err := loadDiffVersion(ctx, tx, &currentDiffVersionID, &previous); err != nil {
				return PullRequest{}, err
			}
		}
		fingerprint := comparisonPatchFingerprint(c)
		if previous.BaseOID != c.BaseOID || previous.HeadOID != c.HeadOID || previous.PatchFingerprint != fingerprint {
			newVersionID := newPullRequestIdentifier()
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO pull_request_versions (id, pull_request_id, base_oid, head_oid, patch_fingerprint)
				VALUES ($1, $2, $3, $4, $5)`, newVersionID, id, c.BaseOID, c.HeadOID, fingerprint); err != nil {
				return PullRequest{}, fmt.Errorf("insert updated pull-request diff version: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE pull_requests SET current_diff_version_id = $2 WHERE id = $1`, id, newVersionID); err != nil {
				return PullRequest{}, fmt.Errorf("set updated pull-request diff version: %w", err)
			}
			// Recording a fingerprint for a migrated snapshot with the same
			// revisions does not change the diff its existing threads refer to.
			if previous.PatchFingerprint != "" || previous.BaseOID != c.BaseOID || previous.HeadOID != c.HeadOID {
				if err := updateReviewThreadFreshness(ctx, tx, id, c); err != nil {
					return PullRequest{}, err
				}
			}
		}
	}
	updated, err := readPullRequest(tx.QueryRowContext(ctx,
		`SELECT `+pullRequestReadColumns+` FROM pull_requests WHERE pull_requests.id = $1`, id))
	if err != nil {
		return PullRequest{}, fmt.Errorf("read edited pull request: %w", err)
	}
	if err := loadDiffVersion(ctx, tx, &updated.DiffVersionID, &updated.CurrentDiffVersion); err != nil {
		return PullRequest{}, err
	}
	updated.DiffVersion = updated.CurrentDiffVersion
	if input.SyncLinkedIssues {
		if err := syncLinkedIssuesTx(ctx, tx, updated, input.ActorID, input.LinkedIssues); err != nil {
			return PullRequest{}, err
		}
	}
	action := "edited"
	if updated.ResolvedHeadOID != currentHeadOID {
		action = "synchronize"
	}
	if err := enqueuePullRequestWebhook(ctx, tx, updated, action, input.ActorID); err != nil {
		return PullRequest{}, err
	}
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
	var closedBy any
	if input.State == StateClosed {
		closedBy = input.ActorID
	}
	if err := tx.QueryRowContext(ctx, `
		UPDATE pull_requests
		SET state = $3, closed_at = CASE WHEN $3 = 'closed' THEN NOW() ELSE NULL END,
		    closed_by = $4, version = version + 1, updated_at = NOW()
		WHERE repository_id = $1 AND number = $2 AND state = $5 AND pending_merge IS NULL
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
	if err := loadDiffVersion(ctx, tx, &updated.DiffVersionID, &updated.CurrentDiffVersion); err != nil {
		return PullRequest{}, err
	}
	updated.DiffVersion = updated.CurrentDiffVersion
	if err := recordEvent(ctx, tx, input.Event); err != nil {
		return PullRequest{}, err
	}
	action := "closed"
	if input.State == StateOpen {
		action = "reopened"
	}
	if err := enqueuePullRequestWebhook(ctx, tx, updated, action, input.ActorID); err != nil {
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
		WHERE repository_id = $1 AND number = $2 AND draft = $4
		  AND state <> 'merged' AND pending_merge IS NULL RETURNING id`,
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
	if err := loadDiffVersion(ctx, tx, &updated.DiffVersionID, &updated.CurrentDiffVersion); err != nil {
		return PullRequest{}, err
	}
	updated.DiffVersion = updated.CurrentDiffVersion
	if err := recordEvent(ctx, tx, input.Event); err != nil {
		return PullRequest{}, err
	}
	action := "ready_for_review"
	if input.Draft {
		action = "converted_to_draft"
	}
	if err := enqueuePullRequestWebhook(ctx, tx, updated, action, input.Event.ActorID); err != nil {
		return PullRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return PullRequest{}, fmt.Errorf("commit pull-request draft change: %w", err)
	}
	return updated, nil
}

func (s *PostgresStore) Timeline(ctx context.Context, pullRequestID string) ([]TimelineRow, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("pull-request store is not configured")
	}
	// Lifecycle events come from the audit ledger; linked-issue and
	// reference events come from the relationship rows themselves, so
	// the two timelines are projections of one record rather than two
	// copies that can drift. The service filters linked rows by the
	// reader's access to the issue's repository.
	rows, err := s.db.QueryContext(ctx, `
		SELECT event.id AS event_id,
		       event.action AS event_action,
		       COALESCE(event.actor_id::text, '') AS event_actor_id,
		       COALESCE(actor.username, '') AS event_actor_name,
		       event.created_at AS event_created_at,
		       '' AS linked_owner,
		       '' AS linked_repository,
		       0 AS linked_number,
		       '' AS linked_repository_id
		FROM audit_events AS event
		LEFT JOIN users AS actor ON actor.id = event.actor_id
		WHERE event.scope_type = 'pull_request' AND event.scope_id = $1
		UNION ALL
		SELECT link.id AS event_id,
		       CASE WHEN link.explicit OR link.closing_keyword THEN 'linked' ELSE 'referenced' END AS event_action,
		       COALESCE(link.created_by::text, '') AS event_actor_id,
		       COALESCE(actor.username, '') AS event_actor_name,
		       link.created_at AS event_created_at,
		       COALESCE(owner.username, '') AS linked_owner,
		       issue_repository.name AS linked_repository,
		       link.issue_number AS linked_number,
		       link.issue_repository_id::text AS linked_repository_id
		FROM linked_issues AS link
		JOIN repositories AS issue_repository ON issue_repository.id = link.issue_repository_id
		LEFT JOIN users AS owner ON owner.id = issue_repository.owner_id
		LEFT JOIN users AS actor ON actor.id = link.created_by
		WHERE link.pull_request_id = $1
		ORDER BY event_created_at, event_id`, pullRequestID)
	if err != nil {
		return nil, fmt.Errorf("read pull-request timeline: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var events []TimelineRow
	for rows.Next() {
		var row TimelineRow
		if err := rows.Scan(&row.ID, &row.Action, &row.ActorID, &row.ActorName, &row.CreatedAt,
			&row.Owner, &row.Repository, &row.Number, &row.LinkedRepositoryID); err != nil {
			return nil, fmt.Errorf("read pull-request timeline event: %w", err)
		}
		events = append(events, row)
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

type diffVersionQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func loadDiffVersion(ctx context.Context, queryer diffVersionQueryer, id *string, version *DiffVersion) error {
	if id == nil || version == nil || *id == "" {
		if version != nil {
			*version = DiffVersion{}
		}
		return nil
	}
	var loaded DiffVersion
	err := queryer.QueryRowContext(ctx, `
		SELECT id, pull_request_id, base_oid, head_oid, patch_fingerprint, created_at
		FROM pull_request_versions WHERE id = $1`, *id).Scan(
		&loaded.ID, &loaded.PullRequestID, &loaded.BaseOID, &loaded.HeadOID,
		&loaded.PatchFingerprint, &loaded.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("pull-request diff version %q is missing", *id)
	}
	if err != nil {
		return fmt.Errorf("read pull-request diff version: %w", err)
	}
	*version = loaded
	return nil
}

// updateReviewThreadFreshness is part of the comparison write transaction.
// Persisting the result here means every reader sees one committed current
// snapshot and its corresponding outdated state, including after a force push.
// An outdated thread stays historical if the same text later reappears.
func updateReviewThreadFreshness(ctx context.Context, tx *sql.Tx, pullRequestID string, comparison Comparison) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, file_path, side, line, COALESCE(start_line, 0), anchor_fingerprint
		FROM review_threads WHERE pull_request_id = $1 AND NOT outdated`, pullRequestID)
	if err != nil {
		return fmt.Errorf("read review thread anchors for diff update: %w", err)
	}
	type anchorRow struct {
		id          string
		anchor      ReviewAnchor
		fingerprint string
	}
	anchors := []anchorRow{}
	for rows.Next() {
		var anchor anchorRow
		if err := rows.Scan(&anchor.id, &anchor.anchor.FilePath, &anchor.anchor.Side, &anchor.anchor.Line, &anchor.anchor.StartLine, &anchor.fingerprint); err != nil {
			_ = rows.Close()
			return fmt.Errorf("read review thread anchor for diff update: %w", err)
		}
		anchors = append(anchors, anchor)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("read review thread anchors for diff update: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close review thread anchors for diff update: %w", err)
	}
	for _, anchor := range anchors {
		if anchorMatchesComparison(anchor.anchor, anchor.fingerprint, comparison) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE review_threads SET outdated = TRUE WHERE id = $1`, anchor.id); err != nil {
			return fmt.Errorf("update review thread freshness: %w", err)
		}
	}
	return nil
}

// GetDiffVersion returns one historical snapshot by its stable identifier.
func (s *PostgresStore) GetDiffVersion(ctx context.Context, id string) (DiffVersion, error) {
	if s == nil || s.db == nil {
		return DiffVersion{}, errors.New("pull-request store is not configured")
	}
	var version DiffVersion
	err := s.db.QueryRowContext(ctx, `
		SELECT id, pull_request_id, base_oid, head_oid, patch_fingerprint, created_at
		FROM pull_request_versions WHERE id = $1`, id).Scan(
		&version.ID, &version.PullRequestID, &version.BaseOID, &version.HeadOID,
		&version.PatchFingerprint, &version.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return DiffVersion{}, ErrNotFound
	}
	if err != nil {
		return DiffVersion{}, fmt.Errorf("read pull-request diff version: %w", err)
	}
	return version, nil
}

// ListDiffVersions returns the immutable comparison history oldest first.
func (s *PostgresStore) ListDiffVersions(ctx context.Context, pullRequestID string) ([]DiffVersion, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("pull-request store is not configured")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, pull_request_id, base_oid, head_oid, patch_fingerprint, created_at
		FROM pull_request_versions WHERE pull_request_id = $1 ORDER BY created_at, id`, pullRequestID)
	if err != nil {
		return nil, fmt.Errorf("list pull-request diff versions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	versions := []DiffVersion{}
	for rows.Next() {
		var version DiffVersion
		if err := rows.Scan(&version.ID, &version.PullRequestID, &version.BaseOID, &version.HeadOID,
			&version.PatchFingerprint, &version.CreatedAt); err != nil {
			return nil, fmt.Errorf("read pull-request diff version: %w", err)
		}
		versions = append(versions, version)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list pull-request diff versions: %w", err)
	}
	return versions, nil
}
