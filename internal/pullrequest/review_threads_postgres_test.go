package pullrequest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

type reviewThreadWorld struct {
	ctx        context.Context
	repos      *repository.Service
	store      *pullrequest.PostgresStore
	service    *pullrequest.LifecycleService
	owner      repository.Principal
	reviewer   repository.Principal
	reader     repository.Principal
	comparison pullrequest.Comparison
	pr         pullrequest.PullRequest
}

func newReviewThreadWorld(t *testing.T) reviewThreadWorld {
	t.Helper()
	db := postgrestest.NewSchema(t).Client.DB
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	addUser := func(name string) repository.Principal {
		t.Helper()
		id := uuid.NewString()
		if _, err := db.ExecContext(ctx, `INSERT INTO users (id, username, username_folded, email, password_hash)
			VALUES ($1, $2, $2, $3, 'unused')`, id, name, name+"@example.com"); err != nil {
			t.Fatal(err)
		}
		return repository.User(id, false)
	}
	w := reviewThreadWorld{
		ctx: ctx, repos: repository.NewService(repository.NewPostgresStore(db)), store: pullrequest.NewPostgresStore(db),
		owner: addUser("owner"), reviewer: addUser("reviewer"), reader: addUser("reader"),
	}
	w.service = pullrequest.NewLifecycleService(w.repos, w.store, nil)
	repo, err := w.repos.Create(ctx, repository.CreateInput{
		Actor: w.owner, OwnerID: w.owner.UserID, Name: "threaded", Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, reader := range []repository.Principal{w.reviewer, w.reader} {
		if _, err := w.repos.GrantAccess(ctx, repository.GrantInput{
			Actor: w.owner, RepoID: repo.ID, UserID: reader.UserID, Role: repository.LevelRead,
		}); err != nil {
			t.Fatal(err)
		}
	}
	w.comparison = pullrequest.Comparison{
		BaseRepositoryID: repo.ID, HeadRepositoryID: repo.ID, BaseRef: "main", HeadRef: "topic",
		BaseOID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", MergeBaseOID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		HeadOID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	w.pr = w.createPR(t)
	return w
}

func (w reviewThreadWorld) createPR(t *testing.T) pullrequest.PullRequest {
	t.Helper()
	pr, err := w.store.Create(w.ctx, pullrequest.StoreCreate{
		ID: uuid.NewString(), RepositoryID: w.comparison.BaseRepositoryID, AuthorID: w.owner.UserID,
		Title: "A change", Comparison: w.comparison,
	})
	if err != nil {
		t.Fatal(err)
	}
	return pr
}

func (w reviewThreadWorld) createThread(t *testing.T, actor repository.Principal, side pullrequest.DiffSide) pullrequest.ReviewThread {
	t.Helper()
	anchor := pullrequest.ReviewAnchor{FilePath: "src/file.go", Side: side, Line: 9, HeadOID: w.pr.ResolvedHeadOID}
	thread, err := w.service.CreateReviewThread(w.ctx, pullrequest.CreateReviewThreadInput{
		Actor: actor, RepositoryID: w.pr.RepositoryID, Number: w.pr.Number, Anchor: anchor, Body: "Please add an example.",
	})
	if err != nil || thread.Anchor != anchor || thread.PullRequestID != w.pr.ID || len(thread.Comments) != 1 {
		t.Fatalf("create review thread = %+v, %v", thread, err)
	}
	if comment := thread.Comments[0]; comment.ThreadID != thread.ID || comment.AuthorID != actor.UserID || comment.Version != 1 {
		t.Fatalf("first review comment = %+v", comment)
	}
	return thread
}

func TestPostgresReviewThreadDiscussion(t *testing.T) {
	w := newReviewThreadWorld(t)
	thread := w.createThread(t, w.reviewer, pullrequest.DiffSideRight)
	other := w.createThread(t, w.reader, pullrequest.DiffSideLeft)
	root := thread.Comments[0]
	read := pullrequest.ListReviewThreadsInput{Actor: w.reader, RepositoryID: w.pr.RepositoryID, Number: w.pr.Number}
	resolution := pullrequest.SetReviewThreadResolutionInput{Actor: w.reader, RepositoryID: read.RepositoryID, Number: read.Number, ThreadID: thread.ID}
	edit := pullrequest.EditReviewCommentInput{
		Actor: w.reader, RepositoryID: read.RepositoryID, Number: read.Number,
		CommentID: root.ID, Body: "Changed text.", ExpectedVersion: root.Version,
	}
	remove := pullrequest.DeleteReviewCommentInput{Actor: w.reader, RepositoryID: read.RepositoryID, Number: read.Number, CommentID: root.ID}
	if err := w.service.ResolveReviewThread(w.ctx, resolution); !errors.Is(err, pullrequest.ErrForbidden) {
		t.Fatalf("resolve as a participant in another thread = %v, want forbidden", err)
	}
	if _, err := w.service.EditReviewComment(w.ctx, edit); !errors.Is(err, pullrequest.ErrForbidden) {
		t.Fatalf("edit another reader's comment = %v, want forbidden", err)
	}
	if err := w.service.DeleteReviewComment(w.ctx, remove); !errors.Is(err, pullrequest.ErrForbidden) {
		t.Fatalf("delete another reader's comment = %v, want forbidden", err)
	}
	resolution.Actor = w.owner
	if err := w.service.ResolveReviewThread(w.ctx, resolution); err != nil {
		t.Fatalf("resolve as a writer without participation: %v", err)
	}
	resolution.Actor = w.reader
	if err := w.service.UnresolveReviewThread(w.ctx, resolution); !errors.Is(err, pullrequest.ErrForbidden) {
		t.Fatalf("unresolve as a reader without participation = %v, want forbidden", err)
	}
	read.UnresolvedOnly = true
	if threads, err := w.service.ListReviewThreads(w.ctx, read); err != nil || len(threads) != 1 || threads[0].ID != other.ID {
		t.Fatalf("unresolved threads = %+v, %v, want only %s", threads, err, other.ID)
	}

	comparison := w.comparison
	comparison.HeadOID = "cccccccccccccccccccccccccccccccccccccccc"
	if _, err := w.store.Edit(w.ctx, pullrequest.StoreEdit{
		RepositoryID: read.RepositoryID, Number: read.Number, ActorID: w.owner.UserID,
		Title: w.pr.Title, ExpectedVersion: w.pr.Version, Comparison: &comparison,
	}); err != nil {
		t.Fatal(err)
	}
	reply, err := w.service.ReplyToReviewThread(w.ctx, pullrequest.ReplyToReviewThreadInput{
		Actor: w.reader, RepositoryID: read.RepositoryID, Number: read.Number, ThreadID: thread.ID, Body: "Example added.",
	})
	if err != nil || reply.ThreadID != thread.ID {
		t.Fatalf("reply after the head moved = %+v, %v", reply, err)
	}
	edit.CommentID, edit.ExpectedVersion, edit.Body = reply.ID, reply.Version, "Example added to the README."
	edited, err := w.service.EditReviewComment(w.ctx, edit)
	if err != nil || edited.Body != edit.Body || edited.EditedAt == nil || edited.Version != reply.Version+1 {
		t.Fatalf("edit reply = %+v, %v", edited, err)
	}
	if _, err := w.service.EditReviewComment(w.ctx, edit); !errors.Is(err, pullrequest.ErrConflict) {
		t.Fatalf("edit reply using stale version = %v, want conflict", err)
	}
	remove.Actor = w.reviewer
	if err := w.service.DeleteReviewComment(w.ctx, remove); err != nil {
		t.Fatalf("delete first comment: %v", err)
	}
	read.UnresolvedOnly = false
	threads, err := w.service.ListReviewThreads(w.ctx, read)
	if err != nil || len(threads) != 2 || threads[0].ID != thread.ID {
		t.Fatalf("all review threads = %+v, %v", threads, err)
	}
	got := threads[0]
	if got.Anchor != thread.Anchor || !got.IsResolved() || got.ResolvedBy != w.owner.UserID || len(got.Comments) != 2 {
		t.Fatalf("thread after reply and deletion = %+v", got)
	}
	if deleted := got.Comments[0]; deleted.ID != root.ID || deleted.ThreadID != thread.ID || deleted.Body != "" || deleted.DeletedAt == nil || deleted.DeletedBy != w.reviewer.UserID {
		t.Fatalf("deleted first comment = %+v", deleted)
	}
	if got.Comments[1].ID != reply.ID || got.Comments[1].Body != edited.Body {
		t.Fatalf("reply after deleting first comment = %+v", got.Comments[1])
	}
	edit.Actor, edit.CommentID, edit.ExpectedVersion = w.reviewer, root.ID, got.Comments[0].Version
	if _, err := w.service.EditReviewComment(w.ctx, edit); !errors.Is(err, pullrequest.ErrReviewCommentDeleted) {
		t.Fatalf("edit deleted comment = %v, want deleted", err)
	}
	resolution.Actor = w.reviewer
	if err := w.service.UnresolveReviewThread(w.ctx, resolution); err != nil {
		t.Fatalf("unresolve as author of the deleted comment: %v", err)
	}
	read.UnresolvedOnly = true
	threads, err = w.service.ListReviewThreads(w.ctx, read)
	if err != nil || len(threads) != 2 || threads[0].IsResolved() || threads[0].ResolvedBy != "" {
		t.Fatalf("unresolved threads after unresolve = %+v, %v", threads, err)
	}

	timeline, err := w.service.Timeline(w.ctx, pullrequest.GetInput{Actor: read.Actor, RepositoryID: read.RepositoryID, Number: read.Number})
	if err != nil || len(timeline) != 3 || timeline[0].Action != "pull_request.thread_resolved" || timeline[1].Action != audit.ActionCommentDeleted || timeline[2].Action != "pull_request.thread_unresolved" {
		t.Fatalf("review thread timeline = %+v, %v", timeline, err)
	}
	remove.Actor, remove.CommentID = w.owner, other.Comments[0].ID
	if err := w.service.DeleteReviewComment(w.ctx, remove); err != nil {
		t.Fatalf("delete only comment as repository writer: %v", err)
	}
	threads, err = w.service.ListReviewThreads(w.ctx, read)
	if err != nil || len(threads) != 2 || threads[1].ID != other.ID || threads[1].Anchor != other.Anchor ||
		len(threads[1].Comments) != 1 || threads[1].Comments[0].DeletedAt == nil {
		t.Fatalf("thread with only a deleted comment = %+v, %v", threads, err)
	}
}

func TestPostgresReviewThreadAccess(t *testing.T) {
	w := newReviewThreadWorld(t)
	thread := w.createThread(t, w.reviewer, pullrequest.DiffSideRight)
	if err := w.repos.RevokeAccess(w.ctx, repository.RevokeInput{Actor: w.owner, RepoID: w.pr.RepositoryID, UserID: w.reviewer.UserID}); err != nil {
		t.Fatal(err)
	}
	otherPR := w.createPR(t)
	for _, test := range []struct {
		name   string
		actor  repository.Principal
		number int64
	}{
		{"revoked participant", w.reviewer, w.pr.Number},
		{"different pull request", w.owner, otherPR.Number},
	} {
		t.Run(test.name, func(t *testing.T) {
			repoID := w.pr.RepositoryID
			threads, err := w.service.ListReviewThreads(w.ctx, pullrequest.ListReviewThreadsInput{Actor: test.actor, RepositoryID: repoID, Number: test.number})
			if test.name == "revoked participant" {
				if !errors.Is(err, pullrequest.ErrNotFound) {
					t.Fatalf("list without repository read = %+v, %v, want not found", threads, err)
				}
				if _, err := w.service.CreateReviewThread(w.ctx, pullrequest.CreateReviewThreadInput{
					Actor: test.actor, RepositoryID: repoID, Number: test.number, Anchor: thread.Anchor, Body: "New thread.",
				}); !errors.Is(err, pullrequest.ErrNotFound) {
					t.Fatalf("create without repository read = %v, want not found", err)
				}
			} else if err != nil || len(threads) != 0 {
				t.Fatalf("list from a different pull request = %+v, %v, want empty list", threads, err)
			}
			if _, err := w.service.ReplyToReviewThread(w.ctx, pullrequest.ReplyToReviewThreadInput{
				Actor: test.actor, RepositoryID: repoID, Number: test.number, ThreadID: thread.ID, Body: "New reply.",
			}); !errors.Is(err, pullrequest.ErrNotFound) {
				t.Fatalf("reply = %v, want not found", err)
			}
			if err := w.service.ResolveReviewThread(w.ctx, pullrequest.SetReviewThreadResolutionInput{
				Actor: test.actor, RepositoryID: repoID, Number: test.number, ThreadID: thread.ID,
			}); !errors.Is(err, pullrequest.ErrNotFound) {
				t.Fatalf("resolve = %v, want not found", err)
			}
			if err := w.service.DeleteReviewComment(w.ctx, pullrequest.DeleteReviewCommentInput{
				Actor: test.actor, RepositoryID: repoID, Number: test.number, CommentID: thread.Comments[0].ID,
			}); !errors.Is(err, pullrequest.ErrNotFound) {
				t.Fatalf("delete = %v, want not found", err)
			}
		})
	}
}

func TestPostgresConcurrentReviewThreadResolutionAndReply(t *testing.T) {
	w := newReviewThreadWorld(t)
	thread := w.createThread(t, w.reviewer, pullrequest.DiffSideRight)
	start := make(chan struct{})
	resolved, replied := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		resolved <- w.service.ResolveReviewThread(w.ctx, pullrequest.SetReviewThreadResolutionInput{
			Actor: w.reviewer, RepositoryID: w.pr.RepositoryID, Number: w.pr.Number, ThreadID: thread.ID,
		})
	}()
	go func() {
		<-start
		_, err := w.service.ReplyToReviewThread(w.ctx, pullrequest.ReplyToReviewThreadInput{
			Actor: w.reader, RepositoryID: w.pr.RepositoryID, Number: w.pr.Number, ThreadID: thread.ID, Body: "Concurrent reply.",
		})
		replied <- err
	}()
	close(start)
	if resolveErr, replyErr := <-resolved, <-replied; resolveErr != nil || replyErr != nil {
		t.Fatalf("concurrent resolve = %v, reply = %v", resolveErr, replyErr)
	}
	threads, err := w.service.ListReviewThreads(w.ctx, pullrequest.ListReviewThreadsInput{
		Actor: w.reader, RepositoryID: w.pr.RepositoryID, Number: w.pr.Number,
	})
	if err != nil || len(threads) != 1 {
		t.Fatalf("list review threads = %+v, %v", threads, err)
	}
	got := threads[0]
	if got.Anchor != thread.Anchor || !got.IsResolved() || got.ResolvedBy != w.reviewer.UserID || len(got.Comments) != 2 || got.Comments[1].Body != "Concurrent reply." {
		t.Fatalf("thread after concurrent resolve and reply = %+v", got)
	}
}
