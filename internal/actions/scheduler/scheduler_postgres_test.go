package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/workflow"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

func TestPostgresClaimsAreTransactionalAndLeased(t *testing.T) {
	// The row lock plus advisory transaction lock are the concurrency
	// mechanisms this test proves against real PostgreSQL.
	schema := postgrestest.NewSchema(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	runID := insertSchedulerRun(t, ctx, schema.Client.DB)
	store := NewPostgresStore(schema.Client.DB)
	jobs, err := Expand(runID, workflow.Definition{Jobs: map[string]workflow.Job{
		"build": {RunsOn: "linux"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertJobs(ctx, jobs); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	start := make(chan struct{})
	claimed := make(chan *Job, 2)
	for _, worker := range []string{"a", "b"} {
		group.Add(1)
		go func(worker string) {
			defer group.Done()
			<-start
			job, err := store.Claim(ctx, worker, time.Unix(500, 0), time.Minute, 1)
			if err != nil {
				t.Errorf("claim %s: %v", worker, err)
				return
			}
			claimed <- job
		}(worker)
	}
	close(start)
	group.Wait()
	close(claimed)
	var running *Job
	for job := range claimed {
		if job != nil {
			if running != nil {
				t.Fatal("two workers claimed one job")
			}
			running = job
		}
	}
	if running == nil {
		t.Fatal("no worker claimed the queued job")
	}
	if err := store.Complete(ctx, running.ID, running.RunnerID, running.Attempt, StateSuccess, "", time.Unix(501, 0)); err != nil {
		t.Fatal(err)
	}
}

func insertSchedulerRun(t *testing.T, ctx context.Context, db *sql.DB) string {
	t.Helper()
	accounts := identity.NewService(identity.NewPostgresStore(db), identity.Argon2idHasher{})
	owner, err := accounts.CreateInitialAdmin(ctx, identity.CreateInitialAdminInput{
		Username: "scheduler-owner", Email: "scheduler-owner@example.com", Password: "correct horse battery staple",
	})
	if err != nil {
		t.Fatal(err)
	}
	repos := repository.NewService(repository.NewPostgresStore(db))
	repo, err := repos.Create(ctx, repository.CreateInput{
		Actor: repository.User(owner.ID, false), OwnerID: owner.ID, Name: "scheduler-repo", Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	workflowID, requestID, runID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	definition, err := json.Marshal(workflow.Definition{Jobs: map[string]workflow.Job{"build": {RunsOn: "linux"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO workflows (id, repository_id, path, commit_sha, definition) VALUES ($1, $2, '.github/workflows/ci.yml', '0123456789abcdef', $3::jsonb)`, workflowID, repo.ID, definition); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO workflow_run_requests (id, workflow_id, repository_id, event_name, idempotency_key, definition_sha, workflow_path) VALUES ($1, $2, $3, 'push', $4, '0123456789abcdef', '.github/workflows/ci.yml')`, requestID, workflowID, repo.ID, requestID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO workflow_runs (id, run_request_id, workflow_id, repository_id, event_name, definition_sha, workflow_path) VALUES ($1, $2, $3, $4, 'push', '0123456789abcdef', '.github/workflows/ci.yml')`, runID, requestID, workflowID, repo.ID); err != nil {
		t.Fatal(err)
	}
	return runID
}

func TestPostgresExpiredLeaseRejectsStaleCompletion(t *testing.T) {
	schema := postgrestest.NewSchema(t)
	ctx := context.Background()
	runID := insertSchedulerRun(t, ctx, schema.Client.DB)
	store := NewPostgresStore(schema.Client.DB)
	jobs, err := Expand(runID, workflow.Definition{Jobs: map[string]workflow.Job{"build": {RunsOn: "linux"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertJobs(ctx, jobs); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.Claim(ctx, "worker", time.Unix(600, 0), time.Second, 1)
	if err != nil || claimed == nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if err := store.Complete(ctx, claimed.ID, claimed.RunnerID, claimed.Attempt, StateSuccess, "", time.Unix(602, 0)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale completion = %v, want ErrLeaseLost", err)
	}
	if err := store.RequeueExpired(ctx, time.Unix(602, 0), 1); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListJobs(ctx, runID)
	if err != nil || len(rows) != 1 || rows[0].State != StateFailure {
		t.Fatalf("expired row = %#v, %v", rows, err)
	}
}
