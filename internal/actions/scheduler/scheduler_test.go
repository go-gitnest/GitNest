package scheduler

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/workflow"
)

func graphJob(needs ...string) workflow.Job {
	return workflow.Job{RunsOn: "linux", Needs: workflow.StringList(needs)}
}

func materialized(t *testing.T, jobs map[string]workflow.Job) (*MemoryStore, []Job) {
	t.Helper()
	store := NewMemoryStore()
	rows, err := Expand("run-1", workflow.Definition{Jobs: jobs})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertJobs(context.Background(), rows); err != nil {
		t.Fatal(err)
	}
	return store, rows
}

func TestBuildGraphRejectsUnknownNeedsAndCycles(t *testing.T) {
	if _, err := BuildGraph(map[string]workflow.Job{"build": graphJob("missing")}); !errors.Is(err, ErrUnknownNeed) {
		t.Fatalf("unknown need error = %v", err)
	}
	if _, err := BuildGraph(map[string]workflow.Job{"a": graphJob("b"), "b": graphJob("a")}); !errors.Is(err, ErrJobCycle) {
		t.Fatalf("cycle error = %v", err)
	}
}

func TestMatrixIncludeExcludeExpansionUsesGitHubSemantics(t *testing.T) {
	got, err := ExpandMatrix(map[string]any{
		"os":   []any{"ubuntu", "windows"},
		"node": []any{"18", "20"},
		"include": []any{
			map[string]any{"color": "green"},
			map[string]any{"color": "pink", "node": "18"},
			map[string]any{"os": "macos", "node": "20", "extra": true},
		},
		"exclude": []any{map[string]any{"os": "windows", "node": "20"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("matrix combinations = %d, want 4: %#v", len(got), got)
	}
	if got[0]["color"] != "pink" || got[0]["node"] != "18" {
		t.Fatalf("include did not overwrite matching combinations: %#v", got[0])
	}
	for _, item := range got {
		if item["os"] == "windows" && item["node"] == "20" {
			t.Fatalf("excluded combination survived: %#v", item)
		}
	}
}

func TestMatrixExpansionCapRejectsBeforeMaterialization(t *testing.T) {
	definition := workflow.Definition{Jobs: map[string]workflow.Job{
		"build": {Strategy: workflow.Strategy{Matrix: map[string]any{"os": []any{"a", "b", "c"}}}},
	}}
	if jobs, err := ExpandWithLimit("run-1", definition, 2); !errors.Is(err, ErrMatrixJobLimit) || jobs != nil {
		t.Fatalf("over-cap expansion = jobs=%#v err=%v", jobs, err)
	}
	jobs, err := ExpandWithLimit("run-1", definition, 3)
	if err != nil || len(jobs) != 3 {
		t.Fatalf("under-cap expansion = jobs=%d err=%v", len(jobs), err)
	}
}

func TestMatrixIncludeCanRestoreExclusionsAndLeavesStandaloneRowsAlone(t *testing.T) {
	got, err := ExpandMatrix(map[string]any{
		"os":      []string{"linux", "windows"},
		"version": []int{1, 2},
		"exclude": []map[string]any{{"os": "windows"}},
		"include": []map[string]any{
			{"os": "windows", "version": 2},
			{"os": "macos"},
			{"os": "macos", "version": 2},
			{"color": "green"},
			{"version": 1, "color": "pink"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []map[string]any{
		{"os": "linux", "version": 1, "color": "pink"},
		{"os": "linux", "version": 2, "color": "green"},
		{"os": "windows", "version": 2},
		{"os": "macos"},
		{"os": "macos", "version": 2},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("matrix = %#v, want %#v", got, want)
	}
}

func TestMatrixSecretSourceRejected(t *testing.T) {
	definition := workflow.Definition{Jobs: map[string]workflow.Job{
		"build": {Strategy: workflow.Strategy{Matrix: map[string]any{"os": []any{"${{ secrets.OS }}"}}}},
	}}
	if _, err := Expand("run-1", definition); !errors.Is(err, ErrMatrixSecret) {
		t.Fatalf("secret matrix error = %v", err)
	}
}

func TestDiamondAndFanOutWaitForAllNeeds(t *testing.T) {
	store, _ := materialized(t, map[string]workflow.Job{
		"root": graphJob(), "left": graphJob("root"), "right": graphJob("root"),
		"finish": graphJob("left", "right"),
	})
	now := time.Unix(100, 0).UTC()
	root, err := store.ClaimJob(context.Background(), "worker-a", now, time.Minute)
	if err != nil || root == nil || root.JobID != "root" {
		t.Fatalf("root claim = %+v, %v", root, err)
	}
	if _, err := store.ClaimJob(context.Background(), "worker-b", now, time.Minute); err != nil {
		t.Fatal(err)
	} else if got := mustJobs(t, store)[1].State; got != StateQueued {
		t.Fatalf("dependent started before root terminal: %v", got)
	}
	if err := store.Complete(context.Background(), root.ID, root.RunnerID, root.Attempt, StateSuccess, "", now); err != nil {
		t.Fatal(err)
	}
	left, _ := store.ClaimJob(context.Background(), "worker-b", now, time.Minute)
	right, _ := store.ClaimJob(context.Background(), "worker-c", now, time.Minute)
	if left == nil || right == nil {
		t.Fatalf("fan-out claims = left=%+v right=%+v", left, right)
	}
	if err := store.Complete(context.Background(), left.ID, left.RunnerID, left.Attempt, StateSuccess, "", now); err != nil {
		t.Fatal(err)
	}
	if finish, _ := store.ClaimJob(context.Background(), "worker-d", now, time.Minute); finish != nil {
		t.Fatal("diamond finish started before every need was terminal")
	}
	if err := store.Complete(context.Background(), right.ID, right.RunnerID, right.Attempt, StateSuccess, "", now); err != nil {
		t.Fatal(err)
	}
	finish, err := store.ClaimJob(context.Background(), "worker-d", now, time.Minute)
	if err != nil || finish == nil || finish.JobID != "finish" {
		t.Fatalf("finish claim = %+v, %v", finish, err)
	}
}

func TestFailurePropagationAndAlwaysCondition(t *testing.T) {
	store, _ := materialized(t, map[string]workflow.Job{
		"build":   graphJob(),
		"normal":  graphJob("build"),
		"cleanup": {RunsOn: "linux", Needs: workflow.StringList{"build"}, If: "always()"},
	})
	now := time.Unix(200, 0).UTC()
	build, _ := store.ClaimJob(context.Background(), "worker", now, time.Minute)
	if err := store.Complete(context.Background(), build.ID, build.RunnerID, build.Attempt, StateFailure, "failed", now); err != nil {
		t.Fatal(err)
	}
	cleanup, err := store.ClaimJob(context.Background(), "worker", now, time.Minute)
	if err != nil || cleanup == nil || cleanup.JobID != "cleanup" {
		t.Fatalf("always job claim = %+v, %v", cleanup, err)
	}
	jobs := mustJobs(t, store)
	for _, job := range jobs {
		if job.JobID == "normal" && job.State != StateSkipped {
			t.Fatalf("failed dependent state = %v, want skipped", job.State)
		}
	}
}

func TestLeaseExpiryRetriesOnceAndRejectsStaleCompletion(t *testing.T) {
	store, _ := materialized(t, map[string]workflow.Job{"build": graphJob()})
	first, _ := store.ClaimJob(context.Background(), "worker-a", time.Unix(300, 0), 10*time.Second)
	if err := store.RequeueExpired(context.Background(), time.Unix(311, 0), 2); err != nil {
		t.Fatal(err)
	}
	second, _ := store.ClaimJob(context.Background(), "worker-b", time.Unix(311, 0), 10*time.Second)
	if second == nil || second.Attempt != 2 {
		t.Fatalf("retry claim = %+v, want attempt 2", second)
	}
	if err := store.Complete(context.Background(), first.ID, first.RunnerID, first.Attempt, StateSuccess, "stale", time.Unix(312, 0)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale completion = %v, want ErrLeaseLost", err)
	}
	if err := store.RequeueExpired(context.Background(), time.Unix(322, 0), 2); err != nil {
		t.Fatal(err)
	}
	jobs := mustJobs(t, store)
	if jobs[0].State != StateFailure || jobs[0].Attempt != 2 {
		t.Fatalf("expired retry final state = %+v", jobs[0])
	}
}

func TestInstanceConcurrencyCapAcrossConcurrentClaims(t *testing.T) {
	// The MemoryStore mutex is the in-process equivalent of the PostgreSQL
	// advisory transaction lock used to enforce the shared cap.
	jobs := map[string]workflow.Job{}
	for _, id := range []string{"a", "b", "c", "d"} {
		jobs[id] = graphJob()
	}
	store, _ := materialized(t, jobs)
	service := New(store, Config{InstanceConcurrency: 2, LeaseDuration: time.Minute})
	start := make(chan struct{})
	var group sync.WaitGroup
	var mu sync.Mutex
	claimed := make([]*Job, 0, 4)
	for i := 0; i < 4; i++ {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			<-start
			job, err := service.Claim(context.Background(), string(rune('a'+i)))
			if err != nil {
				t.Errorf("claim: %v", err)
				return
			}
			if job != nil {
				mu.Lock()
				claimed = append(claimed, job)
				mu.Unlock()
			}
		}(i)
	}
	close(start)
	group.Wait()
	if len(claimed) != 2 {
		t.Fatalf("concurrent claims = %d, want cap 2", len(claimed))
	}
}

func mustJobs(t *testing.T, store *MemoryStore) []Job {
	t.Helper()
	jobs, err := store.ListJobs(context.Background(), "run-1")
	if err != nil {
		t.Fatal(err)
	}
	return jobs
}
