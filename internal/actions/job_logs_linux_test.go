package actions

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/scheduler"
	"github.com/go-gitnest/GitNest/internal/actions/workflow"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type fixtureJobRunner func(context.Context, JobAssignment, StepLogSink) (JobCompletion, error)

func (run fixtureJobRunner) Run(ctx context.Context, job JobAssignment, logs StepLogSink) (JobCompletion, error) {
	return run(ctx, job, logs)
}

func TestPostgresWorkerMasksStoredLogsAndWithholdsForkSecrets(t *testing.T) {
	db, repos, _, owner := batch3Fixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	createRepo := func(name string) repository.Repository {
		t.Helper()
		repo, err := repos.Create(ctx, repository.CreateInput{Actor: owner, OwnerID: owner.UserID, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return repo
	}
	repo, other := createRepo("worker-log"), createRepo("other-log")
	secrets := NewSecretServiceWithInstanceKey(NewPostgresActionSecretStore(db), strings.Repeat("k", 32)).
		WithRepositoryAuthorization(repos)
	const secret = "fixture-mask-this-value"
	encoded := base64.StdEncoding.EncodeToString([]byte(secret))
	if _, err := secrets.PutSecret(ctx, SecretInput{
		Actor: owner, SecretTarget: SecretTarget{RepositoryID: repo.ID}, Name: "PRIVATE_TOKEN", Value: secret,
	}); err != nil {
		t.Fatal(err)
	}

	definition := testDefinition(t, `on: [push, pull_request]
jobs:
  build:
    runs-on: linux
    steps:
      - id: credentials
        name: Credentials
        env:
          JOB_SECRET: ${{ secrets.PRIVATE_TOKEN }}
        run: |
          test -z "${PRIVATE_TOKEN+x}"
          printf 'plain=%s\n' "$JOB_SECRET"
          printf 'encoded=%s\n' "$(printf '%s' "$JOB_SECRET" | base64)"
      - id: boundary
        name: Log boundary
        run: |
          printf '%0*d' 32765 0
          printf 'needle\n'
      - id: capped
        name: Capped step
        run: |
          printf 'needle-second\n'
          printf '%0*d' 4096 0
`)
	var assigned []JobAssignment
	worker := NewJobWorker(db, secrets, fixtureJobRunner(func(ctx context.Context, job JobAssignment, sink StepLogSink) (JobCompletion, error) {
		assigned = append(assigned, job)
		result, err := fixtureExecutor(ExecutorConfig{
			Secrets: job.Secrets, ForkNoSecrets: job.ForkNoSecrets, RuntimeEnv: job.Environment,
			Logs: sink, MaxLogBytes: job.LogByteLimit,
		}).Execute(ctx, job.Definition, job.Job)
		return JobCompletion{Conclusion: result.Conclusion, Error: result.Error}, err
	}))
	worker.logLimit = LogChunkBytes + 256
	admission := NewDatabaseService(db)
	reader := NewLogService(NewPostgresLogStore(db), repos)
	for _, tc := range []struct {
		name string
		fork bool
	}{
		{"push", false},
		{"fork", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := Event{Name: EventPush, ID: tc.name, Ref: "refs/heads/main", After: definition.CommitSHA}
			if tc.fork {
				event.Name, event.Action, event.IsFork = EventPullRequest, "opened", true
			}
			runs, err := admission.Ingest(ctx, repo.ID, []workflow.Definition{definition}, event)
			if err != nil || len(runs) != 1 {
				t.Fatalf("ingest %+v: %v", runs, err)
			}
			worked, err := worker.RunOne(ctx)
			if err != nil || !worked {
				t.Fatalf("run one: worked=%t err=%v", worked, err)
			}
			run := runs[0]
			job, err := worker.jobs.ListJobs(ctx, run.RunID)
			if err != nil || len(job) != 1 || job[0].State != scheduler.StateSuccess {
				t.Fatalf("completed jobs %+v: %v", job, err)
			}
			jobID := job[0].ID
			last := assigned[len(assigned)-1]
			if last.ForkNoSecrets != tc.fork || (len(last.Secrets.Values) == 0) != tc.fork {
				t.Fatal("the job assignment has the wrong secret policy")
			}
			if last.Environment["GITHUB_REPOSITORY"] != "actions-owner/worker-log" || last.Environment["GITHUB_SHA"] != definition.CommitSHA {
				t.Fatalf("unexpected runtime context: %v", last.Environment)
			}
			log, err := reader.Open(ctx, owner, repo.ID, jobID)
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(log)
			if err != nil {
				t.Fatal(err)
			}
			info := log.Info()
			if !info.Truncated || info.Size != worker.logLimit || info.Conclusion != ConclusionSuccess ||
				!strings.HasSuffix(string(data), LogTruncationMarker) {
				t.Fatalf("log info %+v and length %d", info, len(data))
			}
			prefix := "plain=***\nencoded=***\n"
			if tc.fork {
				prefix = "plain=\nencoded=\n"
			}
			if !strings.HasPrefix(string(data), prefix) {
				t.Fatal("stored log has incorrect credential masking")
			}
			var unmasked int
			if err := db.QueryRowContext(ctx, `
				SELECT count(*) FROM job_logs
				WHERE job_id = $1 AND (position($2::bytea IN data) > 0 OR position($3::bytea IN data) > 0
				OR octet_length(data) > $4)`, jobID, []byte(secret), []byte(encoded), LogChunkBytes).Scan(&unmasked); err != nil || unmasked != 0 {
				t.Fatalf("stored chunks were unbounded or exposed secret material: %d rows, %v", unmasked, err)
			}
			matches, err := reader.Search(ctx, owner, repo.ID, jobID, "needle", nil)
			if err != nil || !matches.Truncated || len(matches.Steps) != 2 {
				t.Fatalf("search %+v: %v", matches, err)
			}
			first, second := matches.Steps[0], matches.Steps[1]
			if first.ID != "boundary" || first.Start != int64(len(prefix)) || first.End-first.Start != LogChunkBytes+4 ||
				first.End != second.Start || second.End != info.Size || second.ID != "capped" {
				t.Fatalf("step boundaries %+v", matches.Steps)
			}
			step := 2
			filtered, err := reader.Search(ctx, owner, repo.ID, jobID, "needle", &step)
			if err != nil || len(filtered.Steps) != 1 || filtered.Steps[0].ID != "capped" {
				t.Fatalf("filtered search %+v: %v", filtered, err)
			}
			if _, err := reader.Open(ctx, repository.Anonymous(), repo.ID, jobID); !errors.Is(err, ErrLogNotFound) {
				t.Fatalf("unauthorized read: %v", err)
			}
			if _, err := reader.Search(ctx, repository.Anonymous(), repo.ID, jobID, "needle", nil); !errors.Is(err, ErrLogNotFound) {
				t.Fatalf("unauthorized search: %v", err)
			}
			if _, err := reader.Open(ctx, owner, other.ID, jobID); !errors.Is(err, ErrLogNotFound) {
				t.Fatalf("cross-repository read: %v", err)
			}
			if _, err := db.ExecContext(ctx, `DELETE FROM workflow_runs WHERE id = $1`, run.RunID); err != nil {
				t.Fatal(err)
			}
			var remaining int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM job_logs WHERE job_id = $1`, jobID).Scan(&remaining); err != nil || remaining != 0 {
				t.Fatalf("deleted run still has logs: %d, %v", remaining, err)
			}
		})
	}
}

func TestPostgresLiveLogsBoundReadersAndFenceExpiredLease(t *testing.T) {
	db, repos, _, owner := batch3Fixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	repo, err := repos.Create(ctx, repository.CreateInput{Actor: owner, OwnerID: owner.UserID, Name: "live-log"})
	if err != nil {
		t.Fatal(err)
	}
	definition := testDefinition(t, "on: push\njobs: {build: {runs-on: linux}}")
	if _, err := NewDatabaseService(db).Ingest(ctx, repo.ID, []workflow.Definition{definition}, Event{Name: EventPush, ID: "live"}); err != nil {
		t.Fatal(err)
	}
	jobs := scheduler.NewPostgresStore(db)
	now := time.Now().UTC()
	job, err := jobs.Claim(ctx, "first", now, time.Minute, 1)
	if err != nil || job == nil {
		t.Fatalf("claim %v: %v", job, err)
	}
	store := NewPostgresLogStore(db)
	service := NewLogService(store, repos)
	old := store.forLease(*job, DefaultJobLogBytes)
	if err := old.BeginStep(ctx, job.ID, 0, "initial", "initial"); err != nil {
		t.Fatal(err)
	}
	if err := old.Write(ctx, job.ID, 0, []byte("first ")); err != nil {
		t.Fatal(err)
	}
	if _, err := service.OpenLive(ctx, repository.Anonymous(), repo.ID, job.ID); !errors.Is(err, ErrLogNotFound) {
		t.Fatalf("unauthorized stream: %v", err)
	}
	streams := make([]*LiveJobLog, 0, maxJobLogStreams)
	for range maxJobLogStreams {
		stream, err := service.OpenLive(ctx, owner, repo.ID, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		streams = append(streams, stream)
	}
	if _, err := service.OpenLive(ctx, owner, repo.ID, job.ID); !errors.Is(err, ErrLogStreamLimit) {
		t.Fatalf("stream cap: %v", err)
	}
	data, info, err := streams[0].ReadNext(ctx, 0)
	if err != nil || info.State != scheduler.StateInProgress || string(data) != "first " {
		t.Fatalf("first stream chunk %q, info %+v, err %v", data, info, err)
	}
	streams[0].Close()
	fresh, err := service.OpenLive(ctx, owner, repo.ID, job.ID)
	if err != nil {
		t.Fatalf("stream slot was not released: %v", err)
	}
	defer fresh.Close()

	if _, err := db.ExecContext(ctx, `UPDATE workflow_jobs SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, job.ID); err != nil {
		t.Fatal(err)
	}
	retry, err := jobs.Claim(ctx, "second", time.Now().UTC(), time.Minute, 1)
	if err != nil || retry == nil || retry.ID != job.ID || retry.Attempt != 2 {
		t.Fatalf("retry %v: %v", retry, err)
	}
	if err := old.Write(ctx, job.ID, 0, []byte("stale")); !errors.Is(err, scheduler.ErrLeaseLost) {
		t.Fatalf("a stale worker could append: %v", err)
	}
	current := store.forLease(*retry, DefaultJobLogBytes)
	if err := current.BeginStep(ctx, job.ID, 0, "retry", "retry"); err != nil {
		t.Fatal(err)
	}
	if err := current.Write(ctx, job.ID, 0, []byte("second")); err != nil {
		t.Fatal(err)
	}
	if err := current.EndStep(ctx, job.ID, 0, ConclusionSuccess); err != nil {
		t.Fatal(err)
	}
	if err := jobs.CompleteExecution(ctx, *retry, scheduler.StateSuccess, "", ConclusionSuccess, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	data, info, err = fresh.ReadNext(ctx, 6)
	if err != nil || string(data) != "second" || !info.State.Terminal() {
		t.Fatalf("resumed chunk %q, info %+v, err %v", data, info, err)
	}
	matches, err := service.Search(ctx, owner, repo.ID, job.ID, "first", nil)
	if err != nil || len(matches.Steps) != 1 || matches.Steps[0].End != 6 || matches.Steps[0].Conclusion != "interrupted" {
		t.Fatalf("interrupted boundary %+v: %v", matches, err)
	}
}
