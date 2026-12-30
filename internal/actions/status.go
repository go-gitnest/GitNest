package actions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/webhooks/event"
)

// publishNextCheckReport projects a completed run and its jobs in the same
// transaction that acknowledges publication. A crash leaves the report queued.
func (w *JobWorker) publishNextCheckReport(ctx context.Context) (bool, error) {
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var runID, repositoryID, headRepositoryID, head, name, state string
	var completedAt time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT r.id, r.repository_id, COALESCE(h.id::text, ''), COALESCE(NULLIF(r.head_sha, ''), r.definition_sha),
			COALESCE(NULLIF(f.definition->>'name', ''), r.workflow_path), r.status, r.completed_at
		FROM workflow_runs r
		JOIN workflows f ON f.id = r.workflow_id
		JOIN workflow_run_requests q ON q.id = r.run_request_id
		LEFT JOIN repositories h ON h.id = CASE WHEN r.fork_no_secrets
			THEN NULLIF(q.payload #>> '{pull_request,head,repo,id}', '')::uuid ELSE r.repository_id END
		WHERE r.completed_at IS NOT NULL AND r.checks_reported_completion_at IS DISTINCT FROM r.completed_at
			AND r.status IN ('completed', 'failed', 'cancelled', 'skipped')
		ORDER BY r.completed_at, r.id LIMIT 1 FOR NO KEY UPDATE OF r SKIP LOCKED`).
		Scan(&runID, &repositoryID, &headRepositoryID, &head, &name, &state, &completedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("select completed workflow run: %w", err)
	}

	// Legacy runs with abbreviated heads or unknown fork provenance cannot
	// contribute to a PR's checks.
	if headRepositoryID != "" && fullCheckHead(head) {
		reports, err := checksForRun(ctx, tx, runID, name, head, state)
		if err != nil {
			return false, err
		}
		if err := pullrequest.PublishWorkflowChecks(ctx, tx, pullrequest.WorkflowCheckReport{
			RunID: runID, RepositoryID: repositoryID, HeadRepositoryID: headRepositoryID,
			CompletedAt: completedAt, Checks: reports,
		}); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET checks_reported_completion_at = $2 WHERE id = $1`, runID, completedAt); err != nil {
		return false, fmt.Errorf("acknowledge workflow check publication: %w", err)
	}
	return true, tx.Commit()
}

func fullCheckHead(head string) bool {
	return len(head) >= 40 && len(head) <= 128 && strings.IndexFunc(head, func(r rune) bool {
		return (r < 'a' || r > 'f') && (r < '0' || r > '9')
	}) == -1
}

func checksForRun(ctx context.Context, tx *sql.Tx, runID, workflowName, head, state string) ([]pullrequest.CheckRun, error) {
	name := checkLabel(workflowName, "Workflow", 256)
	reports := map[string]pullrequest.CheckRun{
		name: {Name: name, HeadOID: head, Status: pullrequest.CheckStatusCompleted, Conclusion: checkConclusion(state, "")},
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT job_key, name, state, execution_conclusion FROM workflow_jobs
		WHERE run_id = $1 AND state NOT IN ('queued', 'in_progress') ORDER BY job_key`, runID)
	if err != nil {
		return nil, fmt.Errorf("list completed workflow jobs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, label, jobState, execution string
		if err := rows.Scan(&key, &label, &jobState, &execution); err != nil {
			return nil, err
		}
		jobName := checkLabel(workflowName, "Workflow", 120) + " / " + checkLabel(label, key, 133)
		conclusion := checkConclusion(jobState, execution)
		// Duplicate job names in one run fail closed if any of those jobs
		// failed, was cancelled, or was skipped.
		previous, duplicate := reports[jobName]
		if !duplicate || previous.Conclusion == pullrequest.CheckConclusionSuccess {
			reports[jobName] = pullrequest.CheckRun{
				Name: jobName, HeadOID: head, Status: pullrequest.CheckStatusCompleted, Conclusion: conclusion,
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result := make([]pullrequest.CheckRun, 0, len(reports))
	for _, report := range reports {
		result = append(result, report)
	}
	slices.SortFunc(result, func(a, b pullrequest.CheckRun) int { return strings.Compare(a.Name, b.Name) })
	return result, nil
}

func checkLabel(value, fallback string, limit int) string {
	value = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value))
	if value == "" {
		value = fallback
	}
	runes := []rune(string(event.RedactTokens([]byte(value))))
	return strings.TrimSpace(string(runes[:min(len(runes), limit)]))
}

func checkConclusion(state, execution string) pullrequest.CheckConclusion {
	switch state {
	case "completed", "success":
		return pullrequest.CheckConclusionSuccess
	case "cancelled":
		return pullrequest.CheckConclusionCancelled
	case "skipped":
		return pullrequest.CheckConclusionSkipped
	default:
		if execution == ConclusionTimeout {
			return pullrequest.CheckConclusionTimedOut
		}
		return pullrequest.CheckConclusionFailure
	}
}
