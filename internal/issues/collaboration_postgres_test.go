package issues_test

import (
	"errors"
	"testing"

	"github.com/go-gitnest/GitNest/internal/comments"
	"github.com/go-gitnest/GitNest/internal/issues"
	"github.com/go-gitnest/GitNest/internal/reactions"
	"github.com/go-gitnest/GitNest/internal/repository"
)

func TestTransferChecksBothRepositoriesAndRetiresNumber(t *testing.T) {
	w := newWorld(t, repository.VisibilityPublic)
	ctx := t.Context()
	repos := repository.NewService(repository.NewPostgresStore(w.db))
	dest, err := repos.Create(ctx, repository.CreateInput{Actor: w.owner, OwnerID: w.ownerID, Name: "target", Visibility: repository.VisibilityPrivate})
	if err != nil {
		t.Fatal(err)
	}
	issue := w.open(w.other, "Move me")
	move := issues.TransferInput{Actor: w.other, RepositoryID: w.repoID, Number: issue.Number, DestinationRepositoryID: dest.ID}
	if _, err := w.service.Transfer(ctx, move); !errors.Is(err, issues.ErrForbidden) {
		t.Fatalf("author without write: %v", err)
	}
	grant := func(id string, role repository.Level) {
		t.Helper()
		if _, err := repos.GrantAccess(ctx, repository.GrantInput{Actor: w.owner, RepoID: id, UserID: w.otherID, Role: role}); err != nil {
			t.Fatal(err)
		}
	}
	grant(w.repoID, repository.LevelWrite)
	if _, err := w.service.Transfer(ctx, move); !errors.Is(err, issues.ErrNotFound) {
		t.Fatalf("private destination: %v", err)
	}
	grant(dest.ID, repository.LevelRead)
	old := issues.GetInput{Actor: w.owner, RepositoryID: w.repoID, Number: issue.Number}
	for _, query := range []string{
		`WITH l AS (INSERT INTO labels(id,repository_id,name,name_folded,color) VALUES(gen_random_uuid(),$1,'label','label','ffffff') RETURNING id)
		 INSERT INTO issue_labels(issue_id,label_id) SELECT $2,id FROM l`,
		`WITH m AS (INSERT INTO milestones(id,repository_id,number,title,title_folded) VALUES(gen_random_uuid(),$1,1,'m','m') RETURNING id)
		 UPDATE issues SET milestone_id=(SELECT id FROM m) WHERE id=$2`,
	} {
		if _, err := w.db.ExecContext(ctx, query, w.repoID, issue.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Race two moves of the same address. Only one allocation and one event may survive.
	results := make(chan error, 2)
	for range 2 {
		go func() { _, err := w.service.Transfer(ctx, move); results <- err }()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, issues.ErrNotFound) {
		t.Fatalf("move race: %v, %v", first, second)
	}
	moved, err := w.service.Moved(ctx, old)
	if err != nil || moved.Path() != "/owner/target/issues/1" {
		t.Fatalf("redirect: %s %v", moved.Path(), err)
	}
	old.Actor = repository.Anonymous()
	if _, err := w.service.Moved(ctx, old); !errors.Is(err, issues.ErrNotFound) {
		t.Fatalf("redirect leaked: %v", err)
	}
	var count int
	if err := w.db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE action='issue.transferred' AND scope_id=$1 AND detail->>'to_number'='1'`, issue.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("audit count %d: %v", count, err)
	}
	var clean bool
	if err := w.db.QueryRowContext(ctx, `SELECT milestone_id IS NULL AND NOT EXISTS(SELECT 1 FROM issue_labels WHERE issue_id=$1) FROM issues WHERE id=$1`, issue.ID).Scan(&clean); err != nil || !clean {
		t.Fatalf("metadata: %v %v", clean, err)
	}
	if n := w.open(w.owner, "next").Number; n != 2 {
		t.Fatalf("source number: %d", n)
	}
	next, err := w.service.Create(ctx, issues.CreateInput{Actor: w.owner, RepositoryID: dest.ID, Title: "next"})
	if err != nil || next.Number != 2 {
		t.Fatalf("destination number: %d %v", next.Number, err)
	}
}

func TestTaskAndReactionPermissions(t *testing.T) {
	w := newWorld(t, repository.VisibilityPublic)
	ctx := t.Context()
	repos := repository.NewService(repository.NewPostgresStore(w.db))
	cs := comments.NewService(repos, comments.NewPostgresStore(w.db))
	rs := reactions.NewService(repos, reactions.NewPostgresStore(w.db))
	issue, err := w.service.Create(ctx, issues.CreateInput{Actor: w.other, RepositoryID: w.repoID, Title: "tasks", Body: "- [ ] first"})
	if err != nil {
		t.Fatal(err)
	}
	comment, err := cs.Create(ctx, comments.CreateInput{Actor: w.other, RepositoryID: w.repoID, IssueID: issue.ID, Body: "- [ ] second"})
	if err != nil {
		t.Fatal(err)
	}
	index := 0
	for _, actor := range []repository.Principal{repository.Anonymous(), w.other} {
		updated, ierr := w.service.Edit(ctx, issues.EditInput{Actor: actor, RepositoryID: w.repoID, Number: issue.Number, ExpectedVersion: 1, ToggleTask: &index})
		reply, cerr := cs.Edit(ctx, comments.EditInput{Actor: actor, RepositoryID: w.repoID, IssueID: issue.ID, CommentID: comment.ID, ExpectedVersion: 1, ToggleTask: &index})
		if actor.IsAnonymous() {
			if !errors.Is(ierr, issues.ErrForbidden) || !errors.Is(cerr, comments.ErrForbidden) {
				t.Fatalf("anonymous: %v %v", ierr, cerr)
			}
		} else if ierr != nil || cerr != nil || updated.Body != "- [x] first" || reply.Body != "- [x] second" {
			t.Fatalf("author: %v %v %q %q", ierr, cerr, updated.Body, reply.Body)
		}
	}
	target := reactions.Target{RepositoryID: w.repoID, Kind: reactions.TargetComment, IssueID: issue.ID, CommentID: comment.ID}
	in := reactions.ToggleInput{Actor: w.other, Target: target, Emoji: "rocket"}
	done := make(chan error, 4)
	for range 4 {
		go func() { _, err := rs.Toggle(ctx, in); done <- err }()
	}
	for range 4 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if got, err := rs.List(ctx, w.other, target); err != nil || len(got) != 0 {
		t.Fatalf("even toggles: %+v %v", got, err)
	}
	other := w.open(w.owner, "wrong parent")
	in.Target.IssueID = other.ID
	if _, err := rs.Toggle(ctx, in); !errors.Is(err, reactions.ErrNotFound) {
		t.Fatalf("wrong parent: %v", err)
	}
	in.Target = target
	if err := cs.Delete(ctx, comments.DeleteInput{Actor: w.owner, RepositoryID: w.repoID, IssueID: issue.ID, CommentID: comment.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.Toggle(ctx, in); !errors.Is(err, reactions.ErrNotFound) {
		t.Fatalf("deleted comment: %v", err)
	}
}
