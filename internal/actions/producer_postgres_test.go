package actions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/scheduler"
	"github.com/go-gitnest/GitNest/internal/actions/workflow"
	"github.com/go-gitnest/GitNest/internal/gittransport"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

func fixtureGit(t *testing.T, dir, input string, args ...string) string {
	t.Helper()
	binary := os.Getenv("GITNEST_TEST_GIT_BIN")
	if binary == "" {
		binary = "git"
	}
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.com",
		"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.com")
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func fixtureCommit(t *testing.T, dir, parent string, files map[string]string) string {
	t.Helper()
	if parent != "" {
		fixtureGit(t, dir, "", "read-tree", parent)
	}
	for name, content := range files {
		blob := fixtureGit(t, dir, content, "hash-object", "-w", "--stdin")
		fixtureGit(t, dir, "", "update-index", "--add", "--cacheinfo", "100644,"+blob+","+name)
	}
	args := []string{"commit-tree", fixtureGit(t, dir, "", "write-tree"), "-m", "fixture"}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return fixtureGit(t, dir, "", args...)
}

type actionEventFixture struct {
	db     *sql.DB
	repos  *repository.Service
	owner  repository.Principal
	layout *storage.Layout
	runner *platformgit.Runner
}

func newActionEventFixture(t *testing.T) actionEventFixture {
	t.Helper()
	db, repos, _, owner := batch3Fixture(t)
	root := t.TempDir()
	layout, err := storage.NewLayout(filepath.Join(root, "repos"), filepath.Join(root, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	runner, err := platformgit.NewRunner(os.Getenv("GITNEST_TEST_GIT_BIN"), layout, 4)
	if err != nil {
		if postgrestest.Required("git") {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	return actionEventFixture{db: db, repos: repos, owner: owner, layout: layout, runner: runner}
}

func (f actionEventFixture) repo(t *testing.T, actor repository.Principal, name string) (repository.Repository, string) {
	t.Helper()
	repo, err := f.repos.Create(t.Context(), repository.CreateInput{
		Actor: actor, OwnerID: actor.UserID, Name: name, Visibility: repository.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	path, err := f.layout.EnsureRepository(repo.StorageID)
	if err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, path, "", "init", "--bare", "--initial-branch=main", path)
	return repo, path
}

func (f actionEventFixture) eventWorker(t *testing.T) *EventWorker {
	t.Helper()
	reader, err := gittransport.NewReader(f.runner, f.layout)
	if err != nil {
		t.Fatal(err)
	}
	producer := NewProducer(NewDatabaseService(f.db), workflow.FileDiscovery{Content: reader}).
		WithPathResolver(GitChangedPaths(f.runner, f.layout))
	return NewEventWorker(f.db, producer)
}

func (f actionEventFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func drainActionEvents(t *testing.T, worker *EventWorker) {
	t.Helper()
	for {
		worked, err := worker.RunOne(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			return
		}
	}
}

func TestPostgresPushWorkflowProducer(t *testing.T) {
	f := newActionEventFixture(t)
	repo, remote := f.repo(t, f.owner, "push-actions")
	local := t.TempDir()
	fixtureGit(t, local, "", "init", "--initial-branch=main")
	main := fixtureCommit(t, local, "", map[string]string{"src/base": "before"})
	fixtureGit(t, local, "", "push", remote, main+":refs/heads/main")
	journal, err := gittransport.NewPushEvents(f.db, f.layout, f.runner.Binary())
	if err != nil {
		t.Fatal(err)
	}
	zero := strings.Repeat("0", 40)
	push := func(ref, old, next string) {
		t.Helper()
		finish, err := journal.Begin(t.Context(), repo, f.owner, []gittransport.RefCommand{{Ref: ref, OldValue: old, NewValue: next}})
		if err != nil {
			t.Fatal(err)
		}
		source := next
		if next == zero {
			source = ""
		}
		fixtureGit(t, local, "", "push", remote, source+":"+ref)
		if err := finish(); err != nil {
			t.Fatal(err)
		}
	}
	workflowYAML := "on:\n  push:\n    branches: [feature]\n    paths: ['src/**']\njobs: {build: {runs-on: linux}}\n"
	feature := fixtureCommit(t, local, main, map[string]string{
		"src/new": "hello", ".github/workflows/a.yml": "name: A\n" + workflowYAML,
		".github/workflows/b.yaml":  "name: B\n" + workflowYAML,
		".github/workflows/tag.yml": "on: {push: {tags: ['v*']}}\njobs: {build: {runs-on: linux}}\n",
	})
	push("refs/heads/feature", zero, feature)

	var key string
	var payload []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT idempotency_key, payload FROM workflow_events`).Scan(&key, &payload); err != nil {
		t.Fatal(err)
	}
	// Restart the worker after event receipt, then replay that same delivery.
	worker := f.eventWorker(t)
	drainActionEvents(t, worker)
	if got := f.count(t, `SELECT count(*) FROM workflow_run_requests WHERE head_sha=$1 AND definition_sha=$1 AND actor_id=$2 AND ref='refs/heads/feature' AND payload->>'after'=$1`, feature, f.owner.UserID); got != 2 {
		t.Fatalf("matching requests at feature SHA = %d", got)
	}
	replayed, err := f.eventWorker(t).producer.Push(t.Context(), repo.ID, repo.StorageID, Event{
		ID: key, ActorID: f.owner.UserID, Before: zero, After: feature, Ref: "refs/heads/feature", Payload: payload,
	})
	if err != nil || len(replayed) != 2 || f.count(t, `SELECT count(*) FROM workflow_runs`) != 2 {
		t.Fatalf("duplicate delivery: requests=%d err=%v", len(replayed), err)
	}
	push("refs/heads/other", zero, feature)
	readme := fixtureCommit(t, local, feature, map[string]string{"README.md": "readme"})
	push("refs/heads/feature", feature, readme)
	drainActionEvents(t, worker)
	if n := f.count(t, `SELECT count(*) FROM workflow_runs`); n != 2 {
		t.Fatalf("branch or path mismatch produced a run: %d", n)
	}

	fixtureGit(t, local, "", "tag", "-a", "v1", "-m", "release", readme)
	tag := fixtureGit(t, local, "", "rev-parse", "refs/tags/v1")
	push("refs/tags/v1", zero, tag)
	push("refs/tags/v1", tag, zero)
	drainActionEvents(t, worker)
	if n := f.count(t, `SELECT count(*) FROM workflow_run_requests WHERE ref='refs/tags/v1' AND head_sha=$1 AND payload->>'after'=$2`, readme, tag); n != 1 {
		t.Fatalf("annotated tag requests = %d", n)
	}

	broken := fixtureCommit(t, local, readme, map[string]string{".github/workflows/bad.yml": "on: [malformed", "src/new": "changed"})
	push("refs/heads/feature", readme, broken)
	drainActionEvents(t, worker)
	if n := f.count(t, `SELECT count(*) FROM workflow_event_failures WHERE head_sha=$1 AND error='workflow is invalid'`, broken); n != 1 {
		t.Fatalf("durable discovery failures = %d", n)
	}
	if n := f.count(t, `SELECT count(*) FROM workflow_run_requests WHERE head_sha=$1`, broken); n != 2 {
		t.Fatalf("valid workflows beside an invalid workflow produced %d requests", n)
	}
	push("refs/heads/feature", broken, zero)
	if n := f.count(t, `SELECT count(*) FROM workflow_events`); n != 0 {
		t.Fatalf("deletion queued %d events", n)
	}
}

func TestPostgresForkPRWorkflowProducerAndChecks(t *testing.T) {
	f := newActionEventFixture(t)
	base, basePath := f.repo(t, f.owner, "base-actions")
	actor := repository.User(uuid.NewString(), false)
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO users (id, username, username_folded, email, password_hash)
		VALUES ($1, 'contributor', 'contributor', 'contributor@example.com', 'fixture')`, actor.UserID); err != nil {
		t.Fatal(err)
	}
	headRepo, headPath := f.repo(t, actor, "fork-actions")
	local := t.TempDir()
	fixtureGit(t, local, "", "init", "--initial-branch=main")
	baseSHA := fixtureCommit(t, local, "", map[string]string{"README.md": "base"})
	yaml := "name: CI\non:\n  pull_request:\n    types: [opened, synchronize, closed, reopened]\n    branches: [main]\n    paths: ['src/**']\n  workflow_dispatch: {}\npermissions: {contents: write}\njobs:\n  build: {runs-on: linux}\n"
	head := fixtureCommit(t, local, baseSHA, map[string]string{".github/workflows/ci.yml": yaml, "src/new": "head"})
	fixtureGit(t, local, "", "push", basePath, baseSHA+":refs/heads/main")
	fixtureGit(t, local, "", "push", headPath, head+":refs/heads/topic")
	prStore := pullrequest.NewPostgresStore(f.db)
	lifecycle := pullrequest.NewLifecycleService(f.repos, prStore, pullrequest.NewComparisonService(f.repos, f.runner, f.layout))
	pr, err := lifecycle.Create(t.Context(), pullrequest.CreateInput{
		Actor: actor, BaseRepositoryID: base.ID, HeadRepositoryID: headRepo.ID, BaseRef: "main", HeadRef: "topic", Title: "Fork check",
	})
	if err != nil {
		t.Fatal(err)
	}
	drainActionEvents(t, f.eventWorker(t))
	var runID, workflowID string
	if err := f.db.QueryRowContext(t.Context(), `
		SELECT r.id, r.workflow_id FROM workflow_runs r JOIN workflow_run_requests q ON r.run_request_id=q.id
		WHERE q.repository_id=$1 AND q.actor_id=$2 AND q.head_sha=$3 AND q.definition_sha=$3 AND q.fork_no_secrets AND q.ref='refs/heads/topic'`,
		base.ID, actor.UserID, head).Scan(&runID, &workflowID); err != nil {
		t.Fatal(err)
	}
	if _, err := NewDatabaseService(f.db).FindWorkflowByID(t.Context(), base.ID, workflowID); !errors.Is(err, ErrWorkflowNotFound) {
		t.Fatalf("fork revision available for base dispatch: %v", err)
	}
	secrets := NewSecretService(NewPostgresActionSecretStore(f.db), testActionCipher(t)).WithAuthorization(f.repos, nil)
	if _, err := secrets.PutSecret(t.Context(), SecretInput{Actor: f.owner, SecretTarget: SecretTarget{RepositoryID: base.ID}, Name: "REPO_SECRET", Value: "fixture-secret"}); err != nil {
		t.Fatal(err)
	}
	tokens := NewWorkflowTokenService(NewPostgresWorkflowTokenStore(f.db))
	token, err := tokens.MintForRun(t.Context(), runID, base.ID, workflow.Definition{}, false, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !token.ForkNoSecrets || tokens.Check(t.Context(), token.Token, base.ID, "contents", WorkflowPermissionRead) != nil ||
		!errors.Is(tokens.Check(t.Context(), token.Token, base.ID, "contents", WorkflowPermissionWrite), ErrWorkflowPermission) {
		t.Fatal("fork token policy was not read-only")
	}
	worker := NewJobWorker(f.db, secrets, actionCheckRunner(func(_ context.Context, job JobAssignment, _ StepLogSink) (JobCompletion, error) {
		if !job.ForkNoSecrets || len(job.Secrets.Values) != 0 || len(job.Secrets.Allowlist) != 0 {
			t.Fatal("fork runner received secrets")
		}
		return JobCompletion{Conclusion: ConclusionSuccess}, nil
	}))
	read := pullrequest.GetInput{Actor: actor, RepositoryID: base.ID, Number: pr.Number}
	if _, err := lifecycle.SubmitCheckRun(t.Context(), pullrequest.SubmitCheckRunInput{
		Actor: f.owner, RepositoryID: base.ID, Number: pr.Number, HeadOID: head, Name: "CI",
		Status: pullrequest.CheckStatusQueued, Required: true,
	}); err != nil {
		t.Fatal(err)
	}
	if worked, err := worker.RunOne(t.Context()); err != nil || !worked {
		t.Fatalf("run fork job: %v, %v", worked, err)
	}
	runs, err := lifecycle.ListCheckRuns(t.Context(), read)
	if err != nil || len(runs) != 2 || runs[0].Name != "CI" || !runs[0].Required ||
		runs[0].Conclusion != pullrequest.CheckConclusionSuccess || runs[0].HeadOID != head || runs[0].Annotations == nil {
		t.Fatalf("fork checks: %+v, %v", runs, err)
	}
	passing := runs[0]
	evaluate := func() pullrequest.MergeabilityEvaluation {
		t.Helper()
		snapshot, err := prStore.LoadMergeabilitySnapshot(t.Context(), base.ID, pr.Number)
		if err != nil {
			t.Fatal(err)
		}
		return pullrequest.EvaluateMergeability(snapshot)
	}
	if result := evaluate(); len(result.BlockedChecks) != 0 {
		t.Fatalf("Actions result did not satisfy the existing required check: %+v", result.BlockedChecks)
	}
	if n := f.count(t, `SELECT count(*) FROM audit_events WHERE scope_id=$1 AND action='actions.check_run_reported'`, base.ID); n != 2 {
		t.Fatalf("reported activity events = %d", n)
	}

	// A rerun at this head updates both check identities in place.
	definition, err := workflow.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	definition.Path, definition.CommitSHA = ".github/workflows/ci.yml", head
	payload, err := json.Marshal(map[string]any{"pull_request": map[string]any{"head": map[string]any{"repo": map[string]any{"id": headRepo.ID}}}})
	if err != nil {
		t.Fatal(err)
	}
	requests, err := NewDatabaseService(f.db).Ingest(t.Context(), base.ID, []workflow.Definition{definition}, Event{
		Name: EventPullRequest, ID: "rerun", Action: "opened", BaseRef: "main", Ref: "refs/heads/topic",
		Before: baseSHA, After: head, HeadRepositoryID: headRepo.ID, BaseRepositoryID: base.ID,
		ChangedPaths: []string{"src/new"}, Payload: payload, ActorID: actor.UserID,
	})
	if err != nil || len(requests) != 1 {
		t.Fatalf("ingest rerun: %v, %v", requests, err)
	}
	worker.runner = actionCheckRunner(func(context.Context, JobAssignment, StepLogSink) (JobCompletion, error) {
		return JobCompletion{Conclusion: ConclusionCancelled}, nil
	})
	if worked, err := worker.RunOne(t.Context()); err != nil || !worked {
		t.Fatalf("cancel rerun: %v, %v", worked, err)
	}
	runs, err = lifecycle.ListCheckRuns(t.Context(), read)
	if err != nil || len(runs) != 2 || runs[0].ID != passing.ID || runs[0].Conclusion != pullrequest.CheckConclusionCancelled ||
		runs[1].Conclusion != pullrequest.CheckConclusionCancelled {
		t.Fatalf("rerun checks: %+v, %v", runs, err)
	}
	if result := evaluate(); len(result.BlockedChecks) != 1 || result.BlockedChecks[0].Conclusion != pullrequest.CheckConclusionCancelled {
		t.Fatalf("cancelled check passed: %+v", result.BlockedChecks)
	}
	// A delayed publication of the older success cannot overwrite the rerun.
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workflow_runs SET checks_reported_completion_at=NULL WHERE id=$1`, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.publishNextCheckReport(t.Context()); err != nil {
		t.Fatal(err)
	}
	if result := evaluate(); len(result.BlockedChecks) != 1 || result.BlockedChecks[0].Conclusion != pullrequest.CheckConclusionCancelled {
		t.Fatalf("delayed success overrode cancellation: %+v", result.BlockedChecks)
	}

	next := fixtureCommit(t, local, head, map[string]string{"src/new": "next"})
	fixtureGit(t, local, "", "push", headPath, next+":refs/heads/topic")
	if _, err := lifecycle.SynchronizeComparison(t.Context(), pullrequest.RefreshComparisonInput{
		Actor: actor, RepositoryID: base.ID, Number: pr.Number,
	}); err != nil {
		t.Fatal(err)
	}
	if runs, err := lifecycle.ListCheckRuns(t.Context(), read); err != nil || len(runs) != 0 {
		t.Fatalf("superseded head appeared in current checks: %+v, %v", runs, err)
	}
	if result := evaluate(); result.HeadOID != next || len(result.BlockedChecks) != 1 || result.BlockedChecks[0].Reason != pullrequest.CheckMissing {
		t.Fatalf("required check used a previous head: %+v", result)
	}

	state := pullrequest.CloseInput{Actor: actor, RepositoryID: base.ID, Number: pr.Number}
	if _, err := lifecycle.Close(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	if _, err := lifecycle.Reopen(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	drainActionEvents(t, f.eventWorker(t))
	for _, action := range []string{"synchronize", "closed", "reopened"} {
		if n := f.count(t, `SELECT count(*) FROM workflow_run_requests WHERE head_sha=$1 AND payload->>'action'=$2`, next, action); n != 1 {
			t.Fatalf("%s produced %d requests", action, n)
		}
	}
	jobs, err := scheduler.NewPostgresStore(f.db).ListJobs(t.Context(), requests[0].RunID)
	if err != nil || len(jobs) != 1 || jobs[0].State != scheduler.StateCancelled {
		t.Fatalf("rerun jobs: %v, %v", jobs, err)
	}
}

type actionCheckRunner func(context.Context, JobAssignment, StepLogSink) (JobCompletion, error)

func (f actionCheckRunner) Run(ctx context.Context, assignment JobAssignment, logs StepLogSink) (JobCompletion, error) {
	return f(ctx, assignment, logs)
}
