package pullrequest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
)

// WorkflowCheckReport is the internal Actions worker's report of persisted
// results. The worker derives the repository, head and outcome from its run
// rows. The initiating actor needs no check-write grant or repository admin
// access. This contract exposes no user-facing way to submit an Actions result.
type WorkflowCheckReport struct {
	RunID            string
	RepositoryID     string
	HeadRepositoryID string
	CompletedAt      time.Time
	Checks           []CheckRun
}

// PublishWorkflowChecks records the checks and their activity in the caller's
// completion transaction. For a given head and name, the latest completed
// workflow run wins. Run ID breaks ties, and replaying the winner is a no-op.
func PublishWorkflowChecks(ctx context.Context, tx *sql.Tx, report WorkflowCheckReport) error {
	for _, check := range report.Checks {
		if err := validatePublishedCheck(check); err != nil {
			return err
		}
		encodedAnnotations, err := json.Marshal(append([]CheckAnnotation{}, check.Annotations...))
		if err != nil {
			return err
		}
		// Allow for JSONB's whitespace between entries and object fields.
		if len(encodedAnnotations)+len(check.Annotations)*12 > MaxCheckAnnotationBytes {
			return errors.New("check annotation output is too large")
		}

		var id string
		err = tx.QueryRowContext(ctx, `
			INSERT INTO check_runs (id, repository_id, head_repository_id, workflow_run_id,
				workflow_completed_at, name, head_oid, status, conclusion, summary, annotations)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'completed', $8, $9, $10::jsonb)
			ON CONFLICT (repository_id, head_repository_id, head_oid, name) WHERE repository_id IS NOT NULL
			DO UPDATE SET workflow_run_id = EXCLUDED.workflow_run_id,
				workflow_completed_at = EXCLUDED.workflow_completed_at, conclusion = EXCLUDED.conclusion,
				summary = EXCLUDED.summary, annotations = EXCLUDED.annotations, updated_at = statement_timestamp()
			WHERE (check_runs.workflow_completed_at, check_runs.workflow_run_id) <
				(EXCLUDED.workflow_completed_at, EXCLUDED.workflow_run_id)
			RETURNING id`, newPullRequestIdentifier(), report.RepositoryID, report.HeadRepositoryID,
			report.RunID, report.CompletedAt, check.Name, check.HeadOID, check.Conclusion, check.Summary, encodedAnnotations).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("publish workflow check: %w", err)
		}
		detail := map[string]any{"run_id": report.RunID, "status": check.Status, "conclusion": check.Conclusion}
		// Repository activity can be read without access to a private fork.
		// Its check names and head stay on the authorized PR check surface.
		if report.RepositoryID == report.HeadRepositoryID {
			detail["name"], detail["head_oid"] = check.Name, check.HeadOID
		}
		if err := recordEvent(ctx, tx, audit.Event{
			Action: "actions.check_run_reported", ActorKind: audit.ActorSystem,
			ScopeType: audit.ScopeRepository, ScopeID: report.RepositoryID,
			SubjectType: "check_run", SubjectID: id, Detail: detail,
		}); err != nil {
			return err
		}
	}
	return nil
}
