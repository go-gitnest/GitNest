package actions

import (
	"context"
	"sync"
	"testing"

	"github.com/go-gitnest/GitNest/internal/actions/scheduler"
	"github.com/go-gitnest/GitNest/internal/actions/workflow"
)

func testDefinition(t *testing.T, body string) workflow.Definition {
	t.Helper()
	definition, err := workflow.Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	definition.Path, definition.CommitSHA = ".github/workflows/ci.yml", "0123456789abcdef"
	return definition
}

func TestIngestDeduplicatesEventPerWorkflowAndPreservesDefinitionSHA(t *testing.T) {
	store := NewMemoryStore()
	service := NewService(store)
	definition := testDefinition(t, `on: push
jobs:
  build:
    runs-on: ubuntu
    steps: [{run: go test}]
`)
	event := Event{Name: EventPush, ID: "delivery-1", RepositoryID: "repo", Ref: "refs/heads/main", After: "head-1"}
	first, err := service.Ingest(context.Background(), "repo", []workflow.Definition{definition}, event)
	if err != nil || len(first) != 1 {
		t.Fatalf("first ingest = %#v, err=%v", first, err)
	}
	second, err := service.Ingest(context.Background(), "repo", []workflow.Definition{definition}, event)
	if err != nil || len(second) != 1 {
		t.Fatalf("duplicate ingest = %#v, err=%v", second, err)
	}
	if store.RequestCount() != 1 || store.RunCount() != 1 {
		t.Fatalf("requests=%d runs=%d, want one each", store.RequestCount(), store.RunCount())
	}
	if first[0].DefinitionSHA != definition.CommitSHA || first[0].RunID == "" {
		t.Fatalf("request did not retain immutable revision: %#v", first[0])
	}
	if jobs := store.Jobs(first[0].RunID); len(jobs) != 1 || jobs[0].State != scheduler.StateQueued {
		t.Fatalf("materialized jobs = %#v, want one queued job", jobs)
	}
}

func TestConcurrentDuplicateDeliveryCreatesOneRun(t *testing.T) {
	store := NewMemoryStore()
	service := NewService(store)
	definition := testDefinition(t, `on: push
jobs:
  build:
    runs-on: ubuntu
    steps: [{run: test}]
`)
	event := Event{Name: EventPush, ID: "delivery-concurrent", RepositoryID: "repo", Ref: "main", After: "head"}
	var group sync.WaitGroup
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			if _, err := service.Ingest(context.Background(), "repo", []workflow.Definition{definition}, event); err != nil {
				t.Errorf("concurrent ingest: %v", err)
			}
		}()
	}
	group.Wait()
	if store.RequestCount() != 1 || store.RunCount() != 1 {
		t.Fatalf("requests=%d runs=%d, want one each", store.RequestCount(), store.RunCount())
	}
}

func TestIngestFiltersAndForkPullRequestNoSecrets(t *testing.T) {
	store := NewMemoryStore()
	service := NewService(store)
	definition := testDefinition(t, `on:
  pull_request:
    branches: [main]
    paths: [src/**]
jobs:
  test:
    runs-on: ubuntu
    steps: [{run: test}]
`)
	noMatch, err := service.Ingest(context.Background(), "base", []workflow.Definition{definition}, Event{Name: EventPullRequest, ID: "pr-1", Ref: "feature", ChangedPaths: []string{"README.md"}})
	if err != nil || len(noMatch) != 0 {
		t.Fatalf("non-match = %#v, err=%v", noMatch, err)
	}
	matched, err := service.Ingest(context.Background(), "base", []workflow.Definition{definition}, Event{Name: EventPullRequest, ID: "pr-2", Ref: "main", ChangedPaths: []string{"src/main.go"}, HeadRepositoryID: "fork", BaseRepositoryID: "base"})
	if err != nil || len(matched) != 1 || !matched[0].ForkNoSecrets {
		t.Fatalf("fork match = %#v, err=%v", matched, err)
	}
}

func TestDisabledWorkflowProducesNoRun(t *testing.T) {
	store := NewMemoryStore()
	service := NewService(store)
	definition := testDefinition(t, `disabled: true
on: push
jobs:
  build:
    runs-on: ubuntu
    steps: [{run: test}]
`)
	requests, err := service.Ingest(context.Background(), "repo", []workflow.Definition{definition}, Event{Name: EventPush, ID: "disabled", RepositoryID: "repo", Ref: "main", After: "head"})
	if err != nil || len(requests) != 0 || store.RunCount() != 0 {
		t.Fatalf("disabled workflow = %#v, err=%v, runs=%d", requests, err, store.RunCount())
	}
}

func TestWorkflowDispatchRejectsUnknownAndMistypedInputs(t *testing.T) {
	store := NewMemoryStore()
	service := NewService(store)
	definition := testDefinition(t, `on:
  workflow_dispatch:
    inputs:
      release:
        type: boolean
        required: true
jobs:
  test:
    runs-on: ubuntu
    steps: [{run: test}]
`)
	if _, err := service.Dispatch(context.Background(), "repo", definition, "main", "actor", map[string]any{"release": "yes"}); err == nil {
		t.Fatal("mistyped dispatch input accepted")
	}
	if _, err := service.Dispatch(context.Background(), "repo", definition, "main", "actor", map[string]any{"unknown": true}); err == nil {
		t.Fatal("unknown dispatch input accepted")
	}
}

func TestMatrixCapFailsRunBeforeJobsAreScheduled(t *testing.T) {
	store := NewMemoryStore()
	service := NewService(store).WithLimits(workflow.Limits{MaxMatrixJobs: 2})
	definition := testDefinition(t, `on: push
jobs:
  test:
    runs-on: ubuntu
    strategy:
      matrix:
        os: [linux, windows, macos]
    steps: [{run: test}]
`)
	requests, err := service.Ingest(context.Background(), "repo", []workflow.Definition{definition}, Event{Name: EventPush, ID: "over-cap", RepositoryID: "repo", After: "head"})
	if err == nil || len(requests) != 1 || requests[0].Status != "failed" {
		t.Fatal("over-cap run was accepted")
	}
	if store.RequestCount() != 1 || store.RunCount() != 1 {
		t.Fatalf("failed run was discarded: requests=%d runs=%d", store.RequestCount(), store.RunCount())
	}
}
