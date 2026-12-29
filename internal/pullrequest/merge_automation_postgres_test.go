package pullrequest

import (
	"context"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

// TestPostgresMergeAutomation exercises the durable store end to end:
// enabling auto-merge on a ready pull request merges it, a queue entry
// survives a worker restart and merges exactly once, disabling cancels a
// pending intent, and every ending is in the audit ledger with its reason.
func TestPostgresMergeAutomation(t *testing.T) {
	db := postgrestest.NewSchema(t).Client.DB
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	ownerID := uuid.NewString()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO users (id, username, username_folded, email, password_hash)
		VALUES ($1, 'owner', 'owner', 'owner@example.com', 'unused')`, ownerID); err != nil {
		t.Fatal(err)
	}
	owner := repository.User(ownerID, false)
	repos := repository.NewService(repository.NewPostgresStore(db))
	repo, err := repos.Create(ctx, repository.CreateInput{
		Actor: owner, OwnerID: ownerID, Name: "automation-tested", Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	git := newMergeGitFixture(t, repo.StorageID, repo.StorageID, false)
	// A second target branch and head, so the queue entry stays valid while
	// the auto-merge advances main.
	git.git(t, git.basePath, "", "update-ref", "refs/heads/release", git.base)
	blob := git.git(t, git.basePath, "queued work\n", "hash-object", "-w", "--stdin")
	baseFile := git.git(t, git.basePath, "", "ls-tree", git.common)
	tree := git.git(t, git.basePath, baseFile+"\n100644 blob "+blob+"\tqueued.txt\n", "mktree")
	queuedHead := git.git(t, git.basePath, "", "commit-tree", tree, "-p", git.common, "-m", "queued")
	git.git(t, git.basePath, "", "update-ref", "refs/heads/queued", queuedHead)

	store := NewPostgresStore(db)
	create := func(title, baseRef, headRef, headOID string) PullRequest {
		t.Helper()
		pr, err := store.Create(ctx, StoreCreate{
			ID: uuid.NewString(), AuthorID: ownerID, RepositoryID: repo.ID, Title: title,
			Comparison: Comparison{
				BaseRepositoryID: repo.ID, HeadRepositoryID: repo.ID,
				BaseRef: baseRef, HeadRef: headRef,
				BaseOID: git.base, HeadOID: headOID, MergeBaseOID: git.common,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return pr
	}
	ready := create("Ready change", "main", "feature", git.head)
	queued := create("Queued change", "release", "queued", queuedHead)
	cancelled := create("Cancelled change", "release", "queued", queuedHead)
	// A required check that never completes keeps the cancelled pull
	// request's intent pending until it is disabled.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO check_runs (id, pull_request_id, name, head_oid, status, is_required)
		VALUES ($1, $2, 'build', $3, 'queued', TRUE)`,
		uuid.NewString(), cancelled.ID, queuedHead); err != nil {
		t.Fatal(err)
	}

	service := NewMergeService(repos, store, git.runner, git.layout)
	// Compute conflict states first; auto-merge and the queue refuse to
	// act on an unknown computation.
	if err := NewMergeabilityWorker(service).ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	schedule := func(number int64) ScheduleMergeInput {
		return ScheduleMergeInput{Actor: owner, RepositoryID: repo.ID, Number: number, Method: MergeMethodCommit}
	}

	if err := service.EnableAutoMerge(ctx, schedule(ready.Number)); err != nil {
		t.Fatal(err)
	}
	merged, err := store.Get(ctx, repo.ID, ready.Number)
	if err != nil || merged.State != StateMerged || merged.MergedBy != ownerID {
		t.Fatalf("auto-merged pull request = %+v, %v", merged, err)
	}
	git.assertTarget(t, merged.MergeCommitOID)

	entryID, err := service.EnqueueMerge(ctx, schedule(queued.Number))
	if err != nil {
		t.Fatal(err)
	}
	if again, err := service.EnqueueMerge(ctx, schedule(queued.Number)); err != nil || again != entryID {
		t.Fatalf("re-enqueue = %q, %v; want existing entry %q", again, err, entryID)
	}
	if err := service.EnableAutoMerge(ctx, schedule(cancelled.Number)); err != nil {
		t.Fatal(err)
	}
	if pending, err := store.Get(ctx, repo.ID, cancelled.Number); err != nil || pending.State != StateOpen {
		t.Fatalf("blocked auto-merge pull request = %+v, %v", pending, err)
	}
	if err := service.DisableAutoMerge(ctx, DisableAutoMergeInput{
		Actor: owner, RepositoryID: repo.ID, Number: cancelled.Number,
	}); err != nil {
		t.Fatal(err)
	}

	// Restart: a new store, service, and worker over the same database.
	restartedStore := NewPostgresStore(db)
	restarted := NewMergeAutomationWorker(NewMergeService(repos, restartedStore, git.runner, git.layout))
	if err := restarted.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	queuedAfter, err := restartedStore.Get(ctx, repo.ID, queued.Number)
	if err != nil || queuedAfter.State != StateMerged || queuedAfter.MergedBy != ownerID {
		t.Fatalf("queued pull request after restart = %+v, %v", queuedAfter, err)
	}
	if got := revParseRef(t, git.binary, git.basePath, "release"); got != queuedAfter.MergeCommitOID {
		t.Fatalf("release = %s, want %s", got, queuedAfter.MergeCommitOID)
	}
	if after, err := restartedStore.Get(ctx, repo.ID, cancelled.Number); err != nil || after.State != StateOpen {
		t.Fatalf("cancelled pull request after restart = %+v, %v", after, err)
	}
	var pending int
	if err := db.QueryRowContext(ctx, `
		SELECT (SELECT count(*) FROM merge_queue_entries) +
		       (SELECT count(*) FROM auto_merge_requests)`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending automation rows = %d, %v; want 0", pending, err)
	}
	if err := restarted.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := revParseRef(t, git.binary, git.basePath, "release"); got != queuedAfter.MergeCommitOID {
		t.Fatalf("second pass moved release to %s", got)
	}

	reasons := map[string]string{}
	rows, err := db.QueryContext(ctx, `
		SELECT action, COALESCE(detail->>'reason', '') FROM audit_events
		WHERE action IN ($1, $2, $3, $4) ORDER BY created_at, id`,
		audit.ActionAutoMergeEnabled, audit.ActionAutoMergeDisabled,
		audit.ActionMergeQueueEntryAdded, audit.ActionMergeQueueEntryRemoved)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var action, reason string
		if err := rows.Scan(&action, &reason); err != nil {
			t.Fatal(err)
		}
		reasons[action] = reason
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if reasons[audit.ActionMergeQueueEntryRemoved] != finishMerged {
		t.Fatalf("audit reasons = %v, want queue removal reason %q", reasons, finishMerged)
	}
	if _, ok := reasons[audit.ActionAutoMergeEnabled]; !ok {
		t.Fatalf("audit reasons = %v, want an auto-merge enable record", reasons)
	}
}
