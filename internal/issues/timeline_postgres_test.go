package issues_test

import (
	"errors"
	"testing"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/comments"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/issues"
	"github.com/go-gitnest/GitNest/internal/references"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

func TestBodyAndCommentLinksFollowTheirSource(t *testing.T) {
	ctx := t.Context()
	w := newWorld(t, repository.VisibilityPrivate)
	repos := repository.NewService(repository.NewPostgresStore(w.db))
	refs := references.NewService(identity.NewService(identity.NewPostgresStore(w.db), identity.Argon2idHasher{}), repos)
	w.service.WithReferences(refs)
	conversation := comments.NewService(repos, comments.NewPostgresStore(w.db)).WithReferences(refs)
	target := w.open(w.owner, "target")
	source, err := w.service.Create(ctx, issues.CreateInput{Actor: w.owner, RepositoryID: w.repoID,
		Title: "source", Body: "#1 closes #1 #2 owner/a-repo#2 @other @owner @OWNER"})
	if err != nil {
		t.Fatal(err)
	}
	check := func(wantLinks, wantMentions int) {
		t.Helper()
		var links, mentions int
		err := w.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM issue_references),
			(SELECT count(*) FROM issue_mentions)`).Scan(&links, &mentions)
		if err != nil || links != wantLinks || mentions != wantMentions {
			t.Fatalf("links, mentions = %d, %d, want %d, %d: %v", links, mentions, wantLinks, wantMentions, err)
		}
	}
	check(1, 1)
	var recipient string
	if err := w.db.QueryRowContext(ctx, "SELECT user_id FROM issue_mentions").Scan(&recipient); err != nil || recipient != w.ownerID {
		t.Fatalf("recipient = %q, %v", recipient, err)
	}
	if _, err := repos.GrantAccess(ctx, repository.GrantInput{Actor: w.owner, RepoID: w.repoID, UserID: w.otherID, Role: repository.LevelRead}); err != nil {
		t.Fatal(err)
	}
	comment, err := conversation.Create(ctx, comments.CreateInput{Actor: w.owner, RepositoryID: w.repoID, IssueID: source.ID, Body: "fix #1 @other"})
	if err != nil {
		t.Fatal(err)
	}
	check(2, 2)
	incoming, err := w.service.Timeline(ctx, issues.TimelineInput{GetInput: issues.GetInput{Actor: w.other, RepositoryID: w.repoID, Number: target.Number}})
	if err != nil || len(incoming.Events) != 3 || incoming.Events[2].Action != issues.CrossReferenced || incoming.Events[2].CommentNumber != 1 {
		t.Fatalf("incoming timeline: %+v, %v", incoming, err)
	}
	// Fail after clearing the derived rows to prove the source and both sets roll back.
	_, err = w.stores.Edit(ctx, issues.StoreEdit{RepositoryID: w.repoID, Number: source.Number,
		ExpectedVersion: source.Version, Title: source.Title, Body: "lost", Links: &references.Links{MentionIDs: []string{uuid.NewString()}}})
	if err == nil {
		t.Fatal("a nonexistent recipient should fail the transaction")
	}
	check(2, 2)
	empty := ""
	if _, err := w.service.Edit(ctx, issues.EditInput{Actor: w.owner, RepositoryID: w.repoID, Number: source.Number,
		ExpectedVersion: source.Version, Body: &empty}); err != nil {
		t.Fatal(err)
	}
	check(1, 1)
	edit := comments.EditInput{Actor: w.owner, RepositoryID: w.repoID, IssueID: source.ID, CommentID: comment.ID, Body: "#3", ExpectedVersion: 1}
	if _, err := conversation.Edit(ctx, edit); err != nil {
		t.Fatal(err)
	}
	check(1, 0)
	edit.Body = "@other"
	if _, err := conversation.Edit(ctx, edit); !errors.Is(err, comments.ErrConflict) {
		t.Fatalf("stale edit: %v", err)
	}
	check(1, 0)
	if err := conversation.Delete(ctx, comments.DeleteInput{Actor: w.owner, RepositoryID: w.repoID, IssueID: source.ID, CommentID: comment.ID}); err != nil {
		t.Fatal(err)
	}
	check(0, 0)
}

func TestRecordedClosingIntentUsesCurrentWriteAccess(t *testing.T) {
	ctx := t.Context()
	w := newWorld(t, repository.VisibilityPrivate)
	repos := repository.NewService(repository.NewPostgresStore(w.db))
	w.service.WithReferences(references.NewService(identity.NewService(identity.NewPostgresStore(w.db), identity.Argon2idHasher{}), repos))
	otherRepo, err := insertRepository(ctx, w, "target")
	if err != nil {
		t.Fatal(err)
	}
	grant := func(repo string, level repository.Level) {
		t.Helper()
		if _, err := repos.GrantAccess(ctx, repository.GrantInput{Actor: w.owner, RepoID: repo, UserID: w.otherID, Role: level}); err != nil {
			t.Fatal(err)
		}
	}
	grant(w.repoID, repository.LevelWrite)
	grant(otherRepo, repository.LevelRead)
	target, err := w.service.Create(ctx, issues.CreateInput{Actor: w.other, RepositoryID: otherRepo, Title: "target"})
	if err != nil {
		t.Fatal(err)
	}
	w.open(w.owner, "quoted")
	source, err := w.service.Create(ctx, issues.CreateInput{Actor: w.other, RepositoryID: w.repoID, Title: "source",
		Body: "owner/target#1 Fixes owner/target#1\n\n> closes #1\n\n`fix #1`"})
	if err != nil {
		t.Fatal(err)
	}
	input := issues.GetInput{Actor: w.other, RepositoryID: w.repoID, Number: source.Number}
	apply := func() {
		t.Helper()
		if err := w.service.ApplyClosingReferences(ctx, input, audit.RequestContext{}); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	page, err := w.service.Timeline(ctx, issues.TimelineInput{GetInput: issues.GetInput{Actor: w.other, RepositoryID: otherRepo, Number: 1}})
	if err != nil || len(page.Events) != 2 || page.Events[1].Action != issues.CrossReferenced {
		t.Fatalf("read-only link should survive without a close: %+v, %v", page, err)
	}
	grant(otherRepo, repository.LevelWrite)
	apply()
	apply()
	entries, err := audit.NewReader(w.db).ForSubject(ctx, audit.SubjectIssue, target.ID)
	if err != nil || len(entries) != 2 || entries[1].Action != audit.ActionIssueClosed || entries[1].ActorID != w.otherID {
		t.Fatalf("expected one attributed close: %+v, %v", entries, err)
	}
	quoted, err := w.service.Get(ctx, issues.GetInput{Actor: w.other, RepositoryID: w.repoID, Number: 1})
	if err != nil || quoted.State != issues.StateOpen {
		t.Fatalf("quoted issue: %+v, %v", quoted, err)
	}
}
