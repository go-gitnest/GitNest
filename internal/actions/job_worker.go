package actions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/scheduler"
	"github.com/go-gitnest/GitNest/internal/actions/workflow"
	"github.com/google/uuid"
)

// JobAssignment is the only payload sent to the local runner. Secrets are
// resolved for this lease and travel in memory over its private process pipe.
type JobAssignment struct {
	Job           scheduler.Job       `json:"job"`
	Definition    workflow.Definition `json:"definition"`
	Environment   map[string]string   `json:"environment"`
	Secrets       JobSecretResolution `json:"secrets"`
	ForkNoSecrets bool                `json:"fork_no_secrets"`
	Inputs        map[string]any      `json:"inputs"`
	Vars          map[string]string   `json:"vars"`
	LogByteLimit  int64               `json:"log_byte_limit"`
}

type JobCompletion struct {
	Conclusion string `json:"conclusion"`
	Error      string `json:"error,omitempty"`
}

type JobRunner interface {
	Run(context.Context, JobAssignment, StepLogSink) (JobCompletion, error)
}

type JobWorker struct {
	db        *sql.DB
	jobs      *scheduler.PostgresStore
	scheduler *scheduler.Scheduler
	secrets   *SecretService
	logs      *PostgresLogStore
	runner    JobRunner
	id        string
	heartbeat time.Duration
	logLimit  int64
}

func NewJobWorker(db *sql.DB, secrets *SecretService, runner JobRunner) *JobWorker {
	store := scheduler.NewPostgresStore(db)
	config := scheduler.DefaultConfig()
	return &JobWorker{
		db: db, jobs: store, scheduler: scheduler.New(store, config),
		secrets: secrets, logs: NewPostgresLogStore(db), runner: runner, id: uuid.NewString(),
		heartbeat: config.LeaseDuration / 3, logLimit: DefaultJobLogBytes,
	}
}

func (w *JobWorker) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		worked, err := w.RunOne(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if !errors.Is(err, scheduler.ErrLeaseLost) {
				return err
			}
		}
		if !worked {
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
	}
	return nil
}

// RunOne claims one lease, resolves its immutable inputs and credentials in the
// control plane, and supervises its execution outside this process.
func (w *JobWorker) RunOne(ctx context.Context) (bool, error) {
	reported, err := w.publishNextCheckReport(ctx)
	if err != nil {
		return false, err
	}
	job, err := w.scheduler.Claim(ctx, w.id)
	if err != nil {
		return false, err
	}
	if job == nil {
		// Claim may have skipped the remaining jobs while evaluating needs.
		return reported, w.finishRuns(ctx, "")
	}
	if _, err := w.db.ExecContext(ctx, `
		UPDATE workflow_runs SET status = 'in_progress', started_at = COALESCE(started_at, now())
		WHERE id = $1 AND status = 'queued'`, job.RunID); err != nil {
		return true, err
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	renewed := make(chan error, 1)
	go func() {
		err := w.keepLease(runCtx, *job)
		if err != nil {
			cancel()
		}
		renewed <- err
	}()
	completion, runErr := w.runJob(runCtx, *job)
	cancel()
	if err := <-renewed; err != nil {
		return true, err
	}
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if errors.Is(runErr, scheduler.ErrLeaseLost) {
		return true, runErr
	}
	if runErr != nil {
		if err := w.logs.forLease(*job, w.logLimit).interruptOpenStep(ctx); err != nil {
			return true, err
		}
		completion = JobCompletion{Conclusion: ConclusionFailure, Error: "Actions runner did not complete the job"}
	}
	var state scheduler.State
	switch completion.Conclusion {
	case ConclusionSuccess:
		state = scheduler.StateSuccess
	case ConclusionCancelled:
		state = scheduler.StateCancelled
	case ConclusionSkipped:
		state = scheduler.StateSkipped
	case ConclusionFailure, ConclusionTimeout, ConclusionCommandNotFound, ConclusionShellUnavailable, ConclusionUsesUnsupported:
		state = scheduler.StateFailure
	default:
		state = scheduler.StateFailure
		completion = JobCompletion{Conclusion: ConclusionFailure, Error: "Actions runner reported an invalid conclusion"}
	}
	if err := w.jobs.CompleteExecution(ctx, *job, state, logLabel(completion.Error), completion.Conclusion, time.Now().UTC()); err != nil {
		return true, err
	}
	if err := w.finishRuns(ctx, job.RunID); err != nil {
		return true, err
	}
	_, err = w.publishNextCheckReport(ctx)
	return true, err
}

func (w *JobWorker) keepLease(ctx context.Context, job scheduler.Job) error {
	ticker := time.NewTicker(w.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			renewCtx, cancel := context.WithTimeout(ctx, w.heartbeat/2)
			err := w.scheduler.Heartbeat(renewCtx, job)
			cancel()
			if ctx.Err() != nil {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
}

func (w *JobWorker) runJob(ctx context.Context, job scheduler.Job) (JobCompletion, error) {
	assignment, err := w.assignment(ctx, job)
	if err != nil {
		return JobCompletion{Conclusion: ConclusionFailure, Error: err.Error()}, nil
	}
	return w.runner.Run(ctx, assignment, w.logs.forLease(job, w.logLimit))
}

func (w *JobWorker) assignment(ctx context.Context, job scheduler.Job) (JobAssignment, error) {
	job.RunnerID = ""
	job.Needs = append([]string{}, job.Needs...)
	assignment := JobAssignment{Job: job, LogByteLimit: w.logLimit}
	var repoID, orgID, ref, sha, event, actor, repoName string
	var definitionJSON []byte
	var payloadJSON []byte
	err := w.db.QueryRowContext(ctx, `
		SELECT r.repository_id::text, COALESCE(repo.organization_id::text, ''), q.ref,
		       COALESCE(NULLIF(r.head_sha, ''), r.definition_sha), r.event_name,
		       COALESCE(actor.username, ''), COALESCE(org.login, owner.username, '') || '/' || repo.name,
		       f.definition, q.payload, r.fork_no_secrets
		FROM workflow_runs r JOIN workflows f ON f.id = r.workflow_id AND f.repository_id = r.repository_id
		JOIN workflow_run_requests q ON q.id = r.run_request_id
		JOIN repositories repo ON repo.id = r.repository_id
		LEFT JOIN users owner ON owner.id = repo.owner_id
		LEFT JOIN users actor ON actor.id = q.actor_id
		LEFT JOIN organizations org ON org.id = repo.organization_id
		WHERE r.id = $1`, job.RunID).Scan(&repoID, &orgID, &ref, &sha, &event, &actor, &repoName,
		&definitionJSON, &payloadJSON, &assignment.ForkNoSecrets)
	if err != nil {
		return JobAssignment{}, errors.New("could not load Actions job definition")
	}
	if err := json.Unmarshal(definitionJSON, &assignment.Definition); err != nil {
		return JobAssignment{}, errors.New("could not decode Actions job definition")
	}
	key := baseJobKey(job.JobID)
	definitionJob, ok := assignment.Definition.Jobs[key]
	if !ok {
		return JobAssignment{}, errors.New("job is missing from its workflow definition")
	}
	assignment.Definition.Jobs = map[string]workflow.Job{key: definitionJob}
	assignment.Environment = map[string]string{
		"GITHUB_REF": ref, "GITHUB_SHA": sha, "GITHUB_EVENT_NAME": event,
		"GITHUB_ACTOR": actor, "GITHUB_REPOSITORY": repoName,
		"GITHUB_WORKFLOW": firstValue(assignment.Definition.Name, assignment.Definition.Path),
	}
	if event == EventWorkflowDispatch {
		var dispatch struct {
			Inputs map[string]any `json:"inputs"`
		}
		if err := json.Unmarshal(payloadJSON, &dispatch); err != nil {
			return JobAssignment{}, errors.New("could not decode Actions dispatch inputs")
		}
		assignment.Inputs, err = assignment.Definition.ValidateDispatchInputs(dispatch.Inputs)
		if err != nil {
			return JobAssignment{}, errors.New("could not validate Actions dispatch inputs")
		}
	}
	// W5.13 owns environment approvals. Until then, only repository and
	// opted-in organization credentials can be resolved here.
	assignment.Secrets, err = w.secrets.ResolveForJob(ctx, repoID, orgID, "", assignment.ForkNoSecrets)
	if err != nil {
		return JobAssignment{}, errors.New("could not resolve Actions job secrets")
	}
	assignment.Vars, err = w.secrets.ResolveVariablesForJob(ctx, repoID, orgID, "")
	if err != nil {
		return JobAssignment{}, errors.New("could not resolve Actions job variables")
	}
	return assignment, nil
}

func (w *JobWorker) finishRuns(ctx context.Context, runID string) error {
	_, err := w.db.ExecContext(ctx, `
		UPDATE workflow_runs r
		SET status = CASE
			WHEN EXISTS (SELECT 1 FROM workflow_jobs j WHERE j.run_id = r.id AND j.state = 'failure') THEN 'failed'
			WHEN EXISTS (SELECT 1 FROM workflow_jobs j WHERE j.run_id = r.id AND j.state = 'cancelled') THEN 'cancelled'
			WHEN EXISTS (SELECT 1 FROM workflow_jobs j WHERE j.run_id = r.id AND j.state = 'success') THEN 'completed'
			ELSE 'skipped' END,
			completed_at = now()
		WHERE r.status IN ('queued', 'in_progress') AND (NULLIF($1, '') IS NULL OR r.id = NULLIF($1, '')::uuid)
		  AND EXISTS (SELECT 1 FROM workflow_jobs j WHERE j.run_id = r.id)
		  AND NOT EXISTS (SELECT 1 FROM workflow_jobs j WHERE j.run_id = r.id AND j.state IN ('queued', 'in_progress'))`, runID)
	if err != nil {
		return fmt.Errorf("finish Actions runs: %w", err)
	}
	return nil
}
