package pullrequest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/repository"
)

var _ MergeStore = (*PostgresStore)(nil)

var errMergeStore = errors.New("pull-request merge store is not configured")

func (s *PostgresStore) PrepareMerge(ctx context.Context, pr PullRequest, attempt MergeAttempt) error {
	if s == nil || s.db == nil {
		return errMergeStore
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin merge preparation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := lockPullRequestForMerge(ctx, tx, pr.RepositoryID, pr.Number)
	if err != nil {
		return err
	}
	if err := locked.Mergeable(); err != nil {
		return err
	}
	if locked.ID != pr.ID || locked.Version != pr.Version {
		return ErrConflict
	}
	journal, err := json.Marshal(attempt)
	if err != nil {
		return fmt.Errorf("encode pending merge: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pull_requests SET pending_merge = $2 WHERE id = $1`, locked.ID, journal); err != nil {
		return fmt.Errorf("write pending merge: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit merge preparation: %w", err)
	}
	return nil
}

func (s *PostgresStore) CompleteMerge(ctx context.Context, repositoryID string, number int64, attemptID string, publish MergePublication) (PullRequest, error) {
	if s == nil || s.db == nil {
		return PullRequest{}, errMergeStore
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return PullRequest{}, fmt.Errorf("connect for merge completion: %w", err)
	}
	defer conn.Close()
	// Keep the row lock until the Git callback returns, even when request
	// cancellation stops the ref update. Individual operations use ctx.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return PullRequest{}, fmt.Errorf("begin merge completion: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if attemptID != "" {
		if err := lockReviewPolicy(ctx, tx, repositoryID); err != nil {
			return PullRequest{}, err
		}
	}
	// Lifecycle writes and review submissions take conflicting locks on
	// this row. Reconciliation takes the same lock as publication.
	pr, err := lockPullRequestForMerge(ctx, tx, repositoryID, number)
	if err != nil {
		return PullRequest{}, err
	}
	if !pr.mergePending {
		if attemptID != "" {
			if err := pr.Mergeable(); err != nil {
				return PullRequest{}, err
			}
			return PullRequest{}, ErrConflict
		}
	} else {
		pr, err = s.completePendingMerge(ctx, tx, pr, attemptID, publish)
		if err != nil {
			return PullRequest{}, err
		}
	}
	if err := loadDiffVersion(ctx, tx, &pr.DiffVersionID, &pr.CurrentDiffVersion); err != nil {
		return PullRequest{}, err
	}
	pr.DiffVersion = pr.CurrentDiffVersion
	if err := tx.Commit(); err != nil {
		return PullRequest{}, fmt.Errorf("commit merge completion: %w", err)
	}
	return pr, nil
}

func (s *PostgresStore) completePendingMerge(ctx context.Context, tx *sql.Tx, pr PullRequest, attemptID string, publish MergePublication) (PullRequest, error) {
	var journal []byte
	if err := tx.QueryRowContext(ctx, `SELECT pending_merge FROM pull_requests WHERE id = $1`, pr.ID).Scan(&journal); err != nil {
		return PullRequest{}, fmt.Errorf("read pending merge: %w", err)
	}
	var attempt MergeAttempt
	if err := json.Unmarshal(journal, &attempt); err != nil {
		return PullRequest{}, fmt.Errorf("decode pending merge: %w", err)
	}
	var snapshot ReviewRequirementSnapshot
	var access AccessService
	if attemptID != "" {
		if attempt.ID != attemptID {
			return PullRequest{}, ErrConflict
		}
		var err error
		snapshot, err = loadReviewSnapshot(ctx, tx, pr.RepositoryID, pr.ID, ReviewRequirementSnapshot{
			AuthorID: pr.AuthorID, HeadOID: pr.ResolvedHeadOID,
		})
		if err != nil {
			return PullRequest{}, err
		}
		access = repository.NewService(repository.NewPostgresStore(s.db).WithAccessTransaction(tx)).
			WithOrganizationAccess(organizations.NewService(organizations.NewPostgresStore(s.db).WithAccessTransaction(tx)))
	}
	published, err := publish(access, pr, attempt, snapshot)
	if err != nil {
		return PullRequest{}, err
	}
	if !published {
		if _, err := tx.ExecContext(ctx, `UPDATE pull_requests SET pending_merge = NULL WHERE id = $1`, pr.ID); err != nil {
			return PullRequest{}, fmt.Errorf("clear pending merge: %w", err)
		}
		pr.mergePending = false
		return pr, nil
	}
	return recordMerge(ctx, tx, pr, attempt)
}

func recordMerge(ctx context.Context, tx *sql.Tx, pr PullRequest, attempt MergeAttempt) (PullRequest, error) {
	merged, err := readPullRequest(tx.QueryRowContext(ctx, `
		UPDATE pull_requests
		SET state = 'merged', merge_commit_oid = $2, merged_at = $3, merged_by = $4,
		    pending_merge = NULL, version = version + 1, updated_at = statement_timestamp()
		WHERE id = $1 RETURNING `+pullRequestReadColumns, pr.ID, attempt.CommitOID, attempt.MergedAt, attempt.ActorID))
	if err != nil {
		return PullRequest{}, fmt.Errorf("record pull-request merge: %w", err)
	}
	if err := recordEvent(ctx, tx, audit.Event{
		Action: audit.ActionPullRequestMerged, ActorID: attempt.ActorID, ActorKind: attempt.ActorKind,
		ScopeType: audit.ScopePullRequest, ScopeID: pr.ID, SubjectType: audit.SubjectPullRequest, SubjectID: pr.ID,
		SourceAddress: attempt.Request.SourceAddress, UserAgent: attempt.Request.UserAgent,
		Detail: map[string]any{
			"repository_id": pr.RepositoryID, "number": pr.Number, "base_oid": pr.ResolvedBaseOID,
			"head_oid": pr.ResolvedHeadOID, "merge_commit_oid": attempt.CommitOID,
		},
	}); err != nil {
		return PullRequest{}, err
	}
	return merged, nil
}

func lockPullRequestForMerge(ctx context.Context, tx *sql.Tx, repositoryID string, number int64) (PullRequest, error) {
	pr, err := readPullRequest(tx.QueryRowContext(ctx, `SELECT `+pullRequestReadColumns+`
		FROM pull_requests WHERE repository_id = $1 AND number = $2 FOR NO KEY UPDATE`, repositoryID, number))
	if errors.Is(err, sql.ErrNoRows) {
		return PullRequest{}, ErrNotFound
	}
	if err != nil {
		return PullRequest{}, fmt.Errorf("lock pull request for merge: %w", err)
	}
	return pr, nil
}
