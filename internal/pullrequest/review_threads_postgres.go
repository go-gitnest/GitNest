package pullrequest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

var _ ReviewThreadStore = (*PostgresStore)(nil)

const reviewThreadReadColumns = `review_threads.id, review_threads.pull_request_id,
	review_threads.file_path, review_threads.side, review_threads.line, review_threads.head_oid,
	COALESCE(review_threads.start_line, 0), review_threads.anchor_fingerprint,
	review_threads.created_at, review_threads.resolved_at, COALESCE(review_threads.resolved_by::text, ''),
	COALESCE(review_threads.diff_version_id::text, ''), review_threads.outdated`

const reviewCommentReadColumns = `review_comments.id, review_comments.thread_id,
	COALESCE(review_comments.author_id::text, ''), review_comments.body, review_comments.created_at,
	review_comments.edited_at, review_comments.deleted_at, COALESCE(review_comments.deleted_by::text, ''),
	review_comments.version`

func reviewThreadFields(thread *ReviewThread) []any {
	return []any{&thread.ID, &thread.PullRequestID, &thread.Anchor.FilePath, &thread.Anchor.Side,
		&thread.Anchor.Line, &thread.Anchor.HeadOID, &thread.Anchor.StartLine, &thread.AnchorFingerprint,
		&thread.CreatedAt, &thread.ResolvedAt, &thread.ResolvedBy,
		&thread.DiffVersionID, &thread.Outdated}
}

func reviewCommentFields(comment *ReviewComment) []any {
	return []any{&comment.ID, &comment.ThreadID, &comment.AuthorID, &comment.Body, &comment.CreatedAt,
		&comment.EditedAt, &comment.DeletedAt, &comment.DeletedBy, &comment.Version}
}

func readReviewComment(row interface{ Scan(...any) error }) (ReviewComment, error) {
	var comment ReviewComment
	if err := row.Scan(reviewCommentFields(&comment)...); err != nil {
		return ReviewComment{}, err
	}
	return comment, nil
}

func (s *PostgresStore) CreateReviewThread(ctx context.Context, input StoreCreateReviewThread) (ReviewThread, error) {
	if s == nil || s.db == nil {
		return ReviewThread{}, errReviewThreadStore
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReviewThread{}, fmt.Errorf("begin review thread creation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Keep the PR snapshot stable until the anchor and its first comment commit.
	var (
		version       int
		headOID       string
		diffVersionID string
	)
	if err := tx.QueryRowContext(ctx, `SELECT version, resolved_head_oid, COALESCE(current_diff_version_id::text, '')
		FROM pull_requests WHERE id = $1 FOR SHARE`, input.PullRequestID).Scan(&version, &headOID, &diffVersionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ReviewThread{}, ErrNotFound
		}
		return ReviewThread{}, fmt.Errorf("lock pull request for review thread: %w", err)
	}
	if version != input.ExpectedVersion || headOID != input.Anchor.HeadOID {
		return ReviewThread{}, ErrConflict
	}
	if input.DiffVersionID != "" && input.DiffVersionID != diffVersionID {
		return ReviewThread{}, ErrConflict
	}
	var thread ReviewThread
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO review_threads (id, pull_request_id, file_path, side, line, head_oid, anchor_fingerprint, diff_version_id, start_line)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, '')::uuid, NULLIF($9, 0)) RETURNING `+reviewThreadReadColumns,
		input.ThreadID, input.PullRequestID, input.Anchor.FilePath, string(input.Anchor.Side), input.Anchor.Line,
		input.Anchor.HeadOID, input.AnchorFingerprint, diffVersionID, input.Anchor.StartLine).Scan(reviewThreadFields(&thread)...); err != nil {
		return ReviewThread{}, fmt.Errorf("insert review thread: %w", err)
	}
	if thread.DiffVersionID != "" {
		if err := loadDiffVersion(ctx, tx, &thread.DiffVersionID, &thread.DiffVersion); err != nil {
			return ReviewThread{}, err
		}
	}
	comment, err := readReviewComment(tx.QueryRowContext(ctx, `
		INSERT INTO review_comments (id, thread_id, author_id, body)
		VALUES ($1, $2, $3, $4) RETURNING `+reviewCommentReadColumns,
		input.Comment.ID, thread.ID, input.Comment.AuthorID, input.Comment.Body))
	if err != nil {
		return ReviewThread{}, fmt.Errorf("insert first review comment: %w", err)
	}
	comment.DiffVersionID, comment.DiffVersion, comment.Outdated = thread.DiffVersionID, thread.DiffVersion, thread.Outdated
	thread.Comments = []ReviewComment{comment}
	if err := tx.Commit(); err != nil {
		return ReviewThread{}, fmt.Errorf("commit review thread creation: %w", err)
	}
	return thread, nil
}

func (s *PostgresStore) ListReviewThreads(ctx context.Context, pullRequestID string, unresolvedOnly bool) ([]ReviewThread, error) {
	if s == nil || s.db == nil {
		return nil, errReviewThreadStore
	}
	// review_threads_pull_request_id_created_at_idx and
	// review_threads_pull_request_id_unresolved_idx serve the two thread lists.
	// The join reads the thread state and comments in one snapshot.
	query := `SELECT ` + reviewThreadReadColumns + `, ` + reviewCommentReadColumns + `
		FROM review_threads JOIN review_comments ON review_comments.thread_id = review_threads.id
		WHERE review_threads.pull_request_id = $1`
	if unresolvedOnly {
		query += ` AND review_threads.resolved_at IS NULL`
	}
	query += ` ORDER BY review_threads.created_at, review_threads.id, review_comments.created_at, review_comments.id`
	rows, err := s.db.QueryContext(ctx, query, pullRequestID)
	if err != nil {
		return nil, fmt.Errorf("list review threads: %w", err)
	}
	defer func() { _ = rows.Close() }()
	threads := []ReviewThread{}
	for rows.Next() {
		var thread ReviewThread
		var comment ReviewComment
		if err := rows.Scan(append(reviewThreadFields(&thread), reviewCommentFields(&comment)...)...); err != nil {
			return nil, fmt.Errorf("read review thread and comment: %w", err)
		}
		if len(threads) == 0 || threads[len(threads)-1].ID != thread.ID {
			threads = append(threads, thread)
		}
		last := &threads[len(threads)-1]
		last.Comments = append(last.Comments, comment)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list review threads: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close review threads: %w", err)
	}
	for index := range threads {
		if threads[index].DiffVersionID != "" {
			if err := loadDiffVersion(ctx, s.db, &threads[index].DiffVersionID, &threads[index].DiffVersion); err != nil {
				return nil, err
			}
		}
		for comment := range threads[index].Comments {
			threads[index].Comments[comment].DiffVersionID = threads[index].DiffVersionID
			threads[index].Comments[comment].DiffVersion = threads[index].DiffVersion
			threads[index].Comments[comment].Outdated = threads[index].Outdated
		}
	}
	return threads, nil
}

func (s *PostgresStore) CreateReviewReply(ctx context.Context, pullRequestID string, comment ReviewComment) (ReviewComment, error) {
	if s == nil || s.db == nil {
		return ReviewComment{}, errReviewThreadStore
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReviewComment{}, fmt.Errorf("begin review thread reply: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Reply and resolution take the same row lock. A reply inserts only a
	// comment, so it preserves the anchor and whichever resolution committed.
	var threadID string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM review_threads
		WHERE pull_request_id = $1 AND id = $2 FOR NO KEY UPDATE`, pullRequestID, comment.ThreadID).Scan(&threadID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ReviewComment{}, ErrNotFound
		}
		return ReviewComment{}, fmt.Errorf("lock review thread for reply: %w", err)
	}
	created, err := readReviewComment(tx.QueryRowContext(ctx, `
		INSERT INTO review_comments (id, thread_id, author_id, body)
		VALUES ($1, $2, $3, $4) RETURNING `+reviewCommentReadColumns,
		comment.ID, threadID, comment.AuthorID, comment.Body))
	if err != nil {
		return ReviewComment{}, fmt.Errorf("insert review thread reply: %w", err)
	}
	if err := loadReviewCommentContext(ctx, tx, &created); err != nil {
		return ReviewComment{}, err
	}
	if err := tx.Commit(); err != nil {
		return ReviewComment{}, fmt.Errorf("commit review thread reply: %w", err)
	}
	return created, nil
}

func (s *PostgresStore) GetReviewComment(ctx context.Context, pullRequestID, commentID string) (ReviewComment, error) {
	if s == nil || s.db == nil {
		return ReviewComment{}, errReviewThreadStore
	}
	comment, err := readReviewComment(s.db.QueryRowContext(ctx, `SELECT `+reviewCommentReadColumns+`
		FROM review_comments JOIN review_threads ON review_threads.id = review_comments.thread_id
		WHERE review_threads.pull_request_id = $1 AND review_comments.id = $2`, pullRequestID, commentID))
	if errors.Is(err, sql.ErrNoRows) {
		return ReviewComment{}, ErrNotFound
	}
	if err != nil {
		return ReviewComment{}, fmt.Errorf("read review comment: %w", err)
	}
	if err := loadReviewCommentContext(ctx, s.db, &comment); err != nil {
		return ReviewComment{}, err
	}
	return comment, nil
}

func (s *PostgresStore) EditReviewComment(ctx context.Context, input StoreEditReviewComment) (ReviewComment, error) {
	if s == nil || s.db == nil {
		return ReviewComment{}, errReviewThreadStore
	}
	updated, err := readReviewComment(s.db.QueryRowContext(ctx, `
		UPDATE review_comments SET body = $3, edited_at = statement_timestamp(), version = review_comments.version + 1
		FROM review_threads
		WHERE review_threads.pull_request_id = $1 AND review_comments.id = $2
			AND review_comments.thread_id = review_threads.id
			AND review_comments.version = $4 AND review_comments.deleted_at IS NULL
		RETURNING `+reviewCommentReadColumns, input.PullRequestID, input.CommentID, input.Body, input.ExpectedVersion))
	if errors.Is(err, sql.ErrNoRows) {
		return ReviewComment{}, ErrConflict
	}
	if err != nil {
		return ReviewComment{}, fmt.Errorf("edit review comment: %w", err)
	}
	if err := loadReviewCommentContext(ctx, s.db, &updated); err != nil {
		return ReviewComment{}, err
	}
	return updated, nil
}

func loadReviewCommentContext(ctx context.Context, queryer diffVersionQueryer, comment *ReviewComment) error {
	if comment == nil || comment.ThreadID == "" {
		return nil
	}
	var (
		diffVersionID string
		outdated      bool
	)
	if err := queryer.QueryRowContext(ctx, `
		SELECT COALESCE(diff_version_id::text, ''), outdated
		FROM review_threads WHERE id = $1`, comment.ThreadID).Scan(&diffVersionID, &outdated); err != nil {
		return fmt.Errorf("read review comment diff context: %w", err)
	}
	comment.DiffVersionID = diffVersionID
	comment.Outdated = outdated
	if diffVersionID != "" {
		if err := loadDiffVersion(ctx, queryer, &comment.DiffVersionID, &comment.DiffVersion); err != nil {
			return err
		}
	}
	return nil
}

func (s *PostgresStore) DeleteReviewComment(ctx context.Context, input StoreDeleteReviewComment) error {
	if s == nil || s.db == nil {
		return errReviewThreadStore
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin review comment deletion: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	err = tx.QueryRowContext(ctx, `
		UPDATE review_comments SET body = '', deleted_at = statement_timestamp(), deleted_by = $3,
			version = review_comments.version + 1
		FROM review_threads
		WHERE review_threads.pull_request_id = $1 AND review_comments.id = $2
			AND review_comments.thread_id = review_threads.id AND review_comments.deleted_at IS NULL
		RETURNING review_comments.id`, input.PullRequestID, input.CommentID, input.ActorID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("delete review comment: %w", err)
	}
	if err := recordEvent(ctx, tx, input.Event); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit review comment deletion: %w", err)
	}
	return nil
}

func (s *PostgresStore) HasReviewThreadParticipant(ctx context.Context, pullRequestID, threadID, userID string) (bool, error) {
	if s == nil || s.db == nil {
		return false, errReviewThreadStore
	}
	var participant bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM review_comments WHERE thread_id = review_threads.id AND author_id = $3
	) FROM review_threads WHERE pull_request_id = $1 AND id = $2`, pullRequestID, threadID, userID).Scan(&participant)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("check review thread participation: %w", err)
	}
	return participant, nil
}

func (s *PostgresStore) SetReviewThreadResolution(ctx context.Context, input StoreSetReviewThreadResolution) error {
	if s == nil || s.db == nil {
		return errReviewThreadStore
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin review thread resolution: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var resolved bool
	if err := tx.QueryRowContext(ctx, `SELECT resolved_at IS NOT NULL FROM review_threads
		WHERE pull_request_id = $1 AND id = $2 FOR NO KEY UPDATE`, input.PullRequestID, input.ThreadID).Scan(&resolved); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("lock review thread for resolution: %w", err)
	}
	if resolved == input.Resolved {
		return ErrAlreadyInState
	}
	if _, err := tx.ExecContext(ctx, `UPDATE review_threads
		SET resolved_at = CASE WHEN $3 THEN statement_timestamp() ELSE NULL END,
			resolved_by = CASE WHEN $3 THEN $4::uuid ELSE NULL END
		WHERE pull_request_id = $1 AND id = $2`, input.PullRequestID, input.ThreadID, input.Resolved, input.ActorID); err != nil {
		return fmt.Errorf("set review thread resolution: %w", err)
	}
	if err := recordEvent(ctx, tx, input.Event); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit review thread resolution: %w", err)
	}
	return nil
}
