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

const selectAllowedMergeMethods = `
	SELECT allow_merge_commit, allow_squash_merge, allow_rebase_merge
	FROM repositories WHERE id = $1`

func (s *PostgresStore) GetAllowedMergeMethods(ctx context.Context, repositoryID string) (AllowedMergeMethods, error) {
	if s == nil || s.db == nil {
		return AllowedMergeMethods{}, errMergeStore
	}
	return readAllowedMergeMethods(s.db.QueryRowContext(ctx, selectAllowedMergeMethods, repositoryID))
}

func (s *PostgresStore) SetAllowedMergeMethods(ctx context.Context, input StoreSetAllowedMergeMethods) (AllowedMergeMethods, error) {
	if s == nil || s.db == nil {
		return AllowedMergeMethods{}, errMergeStore
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AllowedMergeMethods{}, fmt.Errorf("begin merge methods update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// This update conflicts with the repository row lock held while a merge
	// is published, so the final method check agrees with the ref update.
	methods, err := readAllowedMergeMethods(tx.QueryRowContext(ctx, `
		UPDATE repositories
		SET allow_merge_commit = $2, allow_squash_merge = $3, allow_rebase_merge = $4, updated_at = NOW()
		WHERE id = $1
		RETURNING allow_merge_commit, allow_squash_merge, allow_rebase_merge`,
		input.RepositoryID, input.Methods.MergeCommit, input.Methods.Squash, input.Methods.Rebase))
	if err != nil {
		return AllowedMergeMethods{}, fmt.Errorf("write allowed merge methods: %w", err)
	}
	if err := recordEvent(ctx, tx, input.Event); err != nil {
		return AllowedMergeMethods{}, err
	}
	if err := tx.Commit(); err != nil {
		return AllowedMergeMethods{}, fmt.Errorf("commit merge methods update: %w", err)
	}
	return methods, nil
}

func readAllowedMergeMethods(row *sql.Row) (AllowedMergeMethods, error) {
	var methods AllowedMergeMethods
	err := row.Scan(&methods.MergeCommit, &methods.Squash, &methods.Rebase)
	if errors.Is(err, sql.ErrNoRows) {
		return AllowedMergeMethods{}, ErrNotFound
	}
	if err != nil {
		return AllowedMergeMethods{}, fmt.Errorf("read allowed merge methods: %w", err)
	}
	return methods, nil
}

func (s *PostgresStore) LoadMergeabilitySnapshot(ctx context.Context, repositoryID string, number int64) (MergeabilitySnapshot, error) {
	if s == nil || s.db == nil {
		return MergeabilitySnapshot{}, errMergeStore
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return MergeabilitySnapshot{}, fmt.Errorf("begin mergeability evaluation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	pullRequestID, reviews, err := loadReviewRequirementSnapshot(ctx, tx, repositoryID, number)
	if err != nil {
		return MergeabilitySnapshot{}, err
	}
	snapshot, err := loadMergeabilityChecks(ctx, tx, pullRequestID, reviews)
	if err != nil {
		return MergeabilitySnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return MergeabilitySnapshot{}, fmt.Errorf("finish mergeability evaluation: %w", err)
	}
	return snapshot, nil
}

func loadMergeabilityChecks(ctx context.Context, tx *sql.Tx, pullRequestID string, reviews ReviewRequirementSnapshot) (MergeabilitySnapshot, error) {
	names, err := listRequiredCheckNames(ctx, tx, pullRequestID)
	if err != nil {
		return MergeabilitySnapshot{}, err
	}
	runs, err := listCheckRuns(ctx, tx, pullRequestID, reviews.HeadOID)
	if err != nil {
		return MergeabilitySnapshot{}, err
	}
	conflicts, err := loadMergeabilityForSnapshot(ctx, tx, pullRequestID)
	if err != nil {
		return MergeabilitySnapshot{}, err
	}
	return MergeabilitySnapshot{
		BaseOID: conflicts.BaseOID, Reviews: reviews,
		RequiredCheckNames: names, CheckRuns: runs, Conflicts: conflicts,
	}, nil
}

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
	// Lifecycle writes, reviews, and check submissions take conflicting
	// locks on this row. Reconciliation takes the same lock as publication.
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
	}
	var refusal error
	if pr.mergePending {
		pr, err = s.completePendingMerge(ctx, tx, pr, attemptID, publish)
		if errors.Is(err, errScheduledMergeChanged) {
			// The automation guard refused publication and cleared the
			// journal; commit that clearing, then report the refusal.
			refusal, err = err, nil
		}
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
	if refusal != nil {
		// The refusal cleared the journal in the committed transaction.
		return PullRequest{}, refusal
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
	if attempt.Method == "" {
		// Journals written before W3.13 describe a merge commit.
		attempt.Method = MergeMethodCommit
	}
	var snapshot MergeabilitySnapshot
	// The access decision shares the publication transaction in both
	// directions: the fresh merge re-checks write access through it
	// before publishing, and recording the merge checks the merging
	// actor's write access in each linked issue's repository before
	// closing it. Reconciliation needs the second even though its
	// publication callback asks nothing.
	access := repository.NewService(repository.NewPostgresStore(s.db).WithAccessTransaction(tx)).
		WithOrganizationAccess(organizations.NewService(organizations.NewPostgresStore(s.db).WithAccessTransaction(tx)))
	var methods AllowedMergeMethods
	if attemptID != "" {
		if attempt.ID != attemptID {
			return PullRequest{}, ErrConflict
		}
		reviews, err := loadReviewSnapshot(ctx, tx, pr.RepositoryID, pr.ID, ReviewRequirementSnapshot{
			AuthorID: pr.AuthorID, HeadOID: pr.ResolvedHeadOID,
		})
		if err != nil {
			return PullRequest{}, err
		}
		snapshot, err = loadMergeabilityChecks(ctx, tx, pr.ID, reviews)
		if err != nil {
			return PullRequest{}, err
		}
		methods, err = readAllowedMergeMethods(tx.QueryRowContext(ctx, selectAllowedMergeMethods, pr.RepositoryID))
		if err != nil {
			return PullRequest{}, err
		}
		if attempt.ScheduledMerge != nil {
			active, err := scheduledMergeActive(ctx, tx, pr.ID, *attempt.ScheduledMerge)
			if err != nil {
				return PullRequest{}, err
			}
			if !active {
				// Auto-merge was disabled or replaced, or the queue entry
				// was removed, after the worker journaled this attempt.
				// Clear the journal and refuse before any Git write. The
				// row lock taken by the guard serializes this check with
				// the disable, so the two cannot both win.
				if _, err := tx.ExecContext(ctx, `UPDATE pull_requests SET pending_merge = NULL WHERE id = $1`, pr.ID); err != nil {
					return PullRequest{}, fmt.Errorf("clear pending merge: %w", err)
				}
				pr.mergePending = false
				return pr, errScheduledMergeChanged
			}
		}
	}
	published, err := publish(access, pr, attempt, snapshot, methods)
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
	return s.recordMerge(ctx, tx, access, pr, attempt)
}

func (s *PostgresStore) recordMerge(ctx context.Context, tx *sql.Tx, access AccessService, pr PullRequest, attempt MergeAttempt) (PullRequest, error) {
	merged, err := readPullRequest(tx.QueryRowContext(ctx, `
		UPDATE pull_requests
		SET state = 'merged', merge_commit_oid = $2, merged_at = $3, merged_by = $4,
		    merge_method = $5, replayed_commit_oids = $6,
		    pending_merge = NULL, version = version + 1, updated_at = statement_timestamp()
		WHERE id = $1 RETURNING `+pullRequestReadColumns,
		pr.ID, attempt.CommitOID, attempt.MergedAt, attempt.ActorID, attempt.Method, attempt.ReplayedCommitOIDs))
	if err != nil {
		return PullRequest{}, fmt.Errorf("record pull-request merge: %w", err)
	}
	// Closing linked issues is part of recording the merge, in this
	// transaction: a merge that committed without its closures, or
	// closures that committed without the merge, would each be a state
	// no later step could distinguish from intent.
	closedIssues, err := s.closeLinkedIssuesTx(ctx, tx, access, pr, attempt)
	if err != nil {
		return PullRequest{}, err
	}
	detail := map[string]any{
		"repository_id": pr.RepositoryID, "number": pr.Number, "base_oid": pr.ResolvedBaseOID,
		"head_oid": pr.ResolvedHeadOID, "merge_commit_oid": attempt.CommitOID, "method": attempt.Method,
	}
	if attempt.Method == MergeMethodRebase {
		detail["replayed_commit_oids"] = attempt.ReplayedCommitOIDs
	}
	if len(closedIssues) > 0 {
		closed := make([]map[string]any, 0, len(closedIssues))
		for _, issue := range closedIssues {
			closed = append(closed, map[string]any{
				"repository_id": issue.RepositoryID, "number": issue.Number,
			})
		}
		detail["closed_linked_issues"] = closed
	}
	if err := recordEvent(ctx, tx, audit.Event{
		Action: audit.ActionPullRequestMerged, ActorID: attempt.ActorID, ActorKind: attempt.ActorKind,
		ScopeType: audit.ScopePullRequest, ScopeID: pr.ID, SubjectType: audit.SubjectPullRequest, SubjectID: pr.ID,
		SourceAddress: attempt.Request.SourceAddress, UserAgent: attempt.Request.UserAgent,
		Detail: detail,
	}); err != nil {
		return PullRequest{}, err
	}
	if err := enqueuePullRequestWebhook(ctx, tx, merged, "closed", attempt.ActorID); err != nil {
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
