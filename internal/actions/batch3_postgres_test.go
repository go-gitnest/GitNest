package actions

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/expr"
	"github.com/go-gitnest/GitNest/internal/actions/scheduler"
	"github.com/go-gitnest/GitNest/internal/actions/workflow"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

func batch3Fixture(t *testing.T) (*sql.DB, *repository.Service, *organizations.Service, repository.Principal) {
	t.Helper()
	db := postgrestest.NewSchema(t).Client.DB
	id := uuid.NewString()
	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO users (id, username, username_folded, email, password_hash)
		VALUES ($1, 'actions-owner', 'actions-owner', 'actions-owner@example.com', 'fixture')`, id); err != nil {
		t.Fatal(err)
	}
	orgs := organizations.NewService(organizations.NewPostgresStore(db))
	repos := repository.NewService(repository.NewPostgresStore(db)).WithOrganizationAccess(orgs)
	return db, repos, orgs, repository.User(id, false)
}

func TestPostgresMatrixPlanningCapAndConcurrentClaims(t *testing.T) {
	db, repos, _, owner := batch3Fixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	repo, err := repos.Create(ctx, repository.CreateInput{Actor: owner, OwnerID: owner.UserID, Name: "matrix"})
	if err != nil {
		t.Fatal(err)
	}
	service := NewDatabaseService(db)
	store := scheduler.NewPostgresStore(db)
	for _, tc := range []struct {
		name string
		size int
		sha  string
	}{
		{"over-cap", workflow.MaxMatrixJobs + 1, "0123456789abcde1"},
		{"under-cap", workflow.MaxMatrixJobs - 1, "0123456789abcde2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			definition := testDefinition(t, "on: push\njobs: {build: {runs-on: linux}}")
			definition.CommitSHA = tc.sha
			job := definition.Jobs["build"]
			values := make([]any, tc.size)
			for i := range values {
				values[i] = i
			}
			job.Strategy.Matrix = map[string]any{"version": values}
			definition.Jobs["build"] = job
			event := Event{Name: EventPush, ID: tc.name}
			runs, err := service.Ingest(ctx, repo.ID, []workflow.Definition{definition}, event)
			if len(runs) != 1 || runs[0].RunID == "" {
				t.Fatalf("ingested %d runs, err=%v", len(runs), err)
			}
			run := runs[0]
			jobs, listErr := store.ListJobs(ctx, run.RunID)
			if listErr != nil {
				t.Fatal(listErr)
			}
			if tc.size > workflow.MaxMatrixJobs {
				if !errors.Is(err, ErrMatrixJobLimit) || run.Status != "failed" || len(jobs) != 0 || !strings.Contains(run.PlanningError, "256") {
					t.Fatalf("over-cap status=%s, jobs=%d, reason=%q, err=%v", run.Status, len(jobs), run.PlanningError, err)
				}
				retry, err := NewDatabaseService(db).WithLimits(workflow.Limits{MaxMatrixJobs: tc.size}).Ingest(ctx, repo.ID, []workflow.Definition{definition}, event)
				if err != nil || len(retry) != 1 || retry[0].RunID != run.RunID || retry[0].PlanningError != run.PlanningError {
					t.Fatalf("replay lost the failed plan: %v", err)
				}
				if claimed, err := store.Claim(ctx, "runner-a", time.Now(), time.Minute, 2); err != nil || claimed != nil {
					t.Fatalf("failed plan yielded a claim: %v", err)
				}
				return
			}
			if err != nil || len(jobs) != tc.size {
				t.Fatalf("under-cap jobs=%d err=%v", len(jobs), err)
			}
			seen := make(map[int]bool, tc.size)
			for _, job := range jobs {
				var payload map[string]int
				if err := json.Unmarshal(job.MatrixPayload, &payload); err != nil {
					t.Fatal(err)
				}
				version, ok := payload["version"]
				if !ok || seen[version] || job.State != scheduler.StateQueued || len(job.Needs) != 0 {
					t.Fatalf("unexpected planned job %s", job.JobID)
				}
				seen[version] = true
			}
			now := time.Now()
			first, err := store.Claim(ctx, "runner-a", now, time.Minute, 2)
			if err != nil || first == nil {
				t.Fatalf("first claim: %v", err)
			}
			second, err := store.Claim(ctx, "runner-b", now, time.Minute, 2)
			if err != nil || second == nil || second.ID == first.ID || second.RunID != first.RunID {
				t.Fatalf("second matrix job did not start concurrently: %v", err)
			}
			if third, err := store.Claim(ctx, "runner-c", now, time.Minute, 2); err != nil || third != nil {
				t.Fatalf("claim beyond concurrency cap: %v", err)
			}
		})
	}
}

func TestPostgresActionSecretsAndRunTokenPolicy(t *testing.T) {
	db, repos, orgs, owner := batch3Fixture(t)
	ctx := t.Context()
	org, err := orgs.Create(ctx, organizations.CreateInput{Actor: owner, Login: "actions-org"})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := repos.Create(ctx, repository.CreateInput{Actor: owner, OwnerID: owner.UserID, OrganizationID: org.ID, Name: "actions"})
	if err != nil {
		t.Fatal(err)
	}
	secretStore := NewPostgresActionSecretStore(db)
	secrets := NewSecretService(secretStore, testActionCipher(t)).WithAuthorization(repos, orgs)
	target := SecretTarget{RepositoryID: repo.ID}
	in := SecretInput{Actor: owner, SecretTarget: target, Name: "REPO_TOKEN", Value: "fixture-secret-before-rotation"}
	initial, err := secrets.PutSecret(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	var ciphertext []byte
	if err := db.QueryRowContext(ctx, `SELECT encrypted_value FROM secrets WHERE id = $1`, initial.ID).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if len(ciphertext) == 0 || bytes.Contains(ciphertext, []byte(in.Value)) {
		t.Fatal("stored secret is not an encrypted envelope")
	}
	in.Value = "fixture-secret-after-rotation"
	rotated, err := secrets.RotateSecret(ctx, in)
	if err != nil || rotated.ID != initial.ID {
		t.Fatalf("rotation did not overwrite the existing secret: %v", err)
	}
	orgTarget := SecretTarget{OrganizationID: org.ID}
	if _, err := secrets.PutSecret(ctx, SecretInput{Actor: owner, SecretTarget: orgTarget, Name: "ORG_TOKEN", Value: "fixture-org-secret"}); err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.PutVariable(ctx, VariableInput{Actor: owner, SecretTarget: orgTarget, Name: "REGION", Value: "west"}); err != nil {
		t.Fatal(err)
	}
	resolved, err := secrets.ResolveForJob(ctx, repo.ID, org.ID, "", false)
	if err != nil || len(resolved.Values) != 1 || resolved.Values[in.Name] != in.Value || resolved.Allowlist["ORG_TOKEN"] {
		t.Fatalf("unexpected resolution before opt-in: %v", err)
	}
	if err := secrets.SetOrganizationOptIn(ctx, owner, repo.ID, org.ID, true); err != nil {
		t.Fatal(err)
	}
	resolved, err = secrets.ResolveForJob(ctx, repo.ID, org.ID, "", false)
	if err != nil || resolved.Values["ORG_TOKEN"] != "fixture-org-secret" || !resolved.Allowlist["ORG_TOKEN"] {
		t.Fatalf("organization secret not available after opt-in: %v", err)
	}
	vars, err := secrets.ResolveVariablesForJob(ctx, repo.ID, org.ID, "")
	if err != nil || vars["REGION"] != "west" {
		t.Fatalf("organization variable not available after opt-in: %v", err)
	}

	actions := NewDatabaseService(db)
	tokens := NewWorkflowTokenService(NewPostgresWorkflowTokenStore(db))
	definition := testDefinition(t, "on: [push, pull_request]\npermissions: {contents: write}\njobs: {build: {runs-on: linux}}")
	for _, tc := range []struct {
		event Event
		fork  bool
	}{
		{event: Event{Name: EventPush, ID: "push"}},
		{event: Event{Name: EventPullRequest, ID: "fork", BaseRepositoryID: repo.ID, HeadRepositoryID: uuid.NewString()}, fork: true},
	} {
		requests, err := actions.Ingest(ctx, repo.ID, []workflow.Definition{definition}, tc.event)
		if err != nil || len(requests) != 1 || requests[0].ForkNoSecrets != tc.fork {
			t.Fatalf("ingest %s: %v", tc.event.ID, err)
		}
		runID := requests[0].RunID
		if _, err := tokens.MintForRun(ctx, runID, uuid.NewString(), definition, false, time.Now().Add(time.Hour)); !errors.Is(err, ErrWorkflowTokenRepository) {
			t.Fatalf("cross-repository token issuance: %v", err)
		}
		// The stored policy controls issuance even if the caller supplies a
		// different declaration or omits the fork flag.
		token, err := tokens.MintForRun(ctx, runID, repo.ID, workflow.Definition{Permissions: workflow.Permissions{"*": "write-all"}}, false, time.Now().Add(time.Hour))
		if err != nil || token.ForkNoSecrets != tc.fork {
			t.Fatalf("mint %s: %v", tc.event.ID, err)
		}
		if err := tokens.Check(ctx, token.Token, repo.ID, "contents", WorkflowPermissionRead); err != nil {
			t.Fatal(err)
		}
		if err := tokens.Check(ctx, token.Token, repo.ID, "issues", WorkflowPermissionWrite); !errors.Is(err, ErrWorkflowPermission) {
			t.Fatalf("unrequested write: %v", err)
		}
		if err := tokens.Check(ctx, token.Token, uuid.NewString(), "contents", WorkflowPermissionRead); !errors.Is(err, ErrWorkflowTokenRepository) {
			t.Fatalf("cross-repository token use: %v", err)
		}
		writeErr := tokens.Check(ctx, token.Token, repo.ID, "contents", WorkflowPermissionWrite)
		if tc.fork {
			if !errors.Is(writeErr, ErrWorkflowPermission) {
				t.Fatalf("fork write: %v", writeErr)
			}
			resolved, err := secrets.ResolveForJob(ctx, token.RepositoryID, org.ID, "", token.ForkNoSecrets)
			if err != nil || len(resolved.Values) != 0 || len(resolved.Allowlist) != 0 {
				t.Fatalf("fork had secret access: %v", err)
			}
			value, err := expr.Evaluate("secrets.REPO_TOKEN", expr.Context{Secrets: resolved.Values, AllowedSecrets: resolved.Allowlist})
			if err != nil || value != "" {
				t.Fatalf("fork expression had secret access: %v", err)
			}
			if err := tokens.Revoke(ctx, token.ID); err != nil {
				t.Fatal(err)
			}
			if err := tokens.Check(ctx, token.Token, repo.ID, "contents", WorkflowPermissionRead); !errors.Is(err, ErrWorkflowTokenRevoked) {
				t.Fatalf("revoked token accepted: %v", err)
			}
			continue
		}
		if writeErr != nil {
			t.Fatalf("explicitly requested write denied: %v", writeErr)
		}
		var digest []byte
		if err := db.QueryRowContext(ctx, `SELECT token_hash FROM workflow_tokens WHERE id = $1`, token.ID).Scan(&digest); err != nil || !bytes.Equal(digest, tokenDigest(token.Token)) {
			t.Fatalf("token digest was not persisted: %v", err)
		}
		jobs := scheduler.NewPostgresStore(db)
		now := time.Now()
		job, err := jobs.Claim(ctx, "runner", now, time.Minute, 1)
		if err != nil || job == nil || job.RunID != runID {
			t.Fatalf("claim run job: %v", err)
		}
		if err := jobs.Complete(ctx, job.ID, job.RunnerID, job.Attempt, scheduler.StateSuccess, "", now); err != nil {
			t.Fatal(err)
		}
		if err := tokens.Check(ctx, token.Token, repo.ID, "contents", WorkflowPermissionRead); !errors.Is(err, ErrWorkflowTokenExpired) {
			t.Fatalf("token survived run completion: %v", err)
		}
	}
}
