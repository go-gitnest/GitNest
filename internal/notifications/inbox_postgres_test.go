package notifications_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/comments"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/issues"
	"github.com/go-gitnest/GitNest/internal/notifications"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/references"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

type fixture struct {
	t        *testing.T
	ctx      context.Context
	db       *sql.DB
	repos    *repository.Service
	issues   *issues.Service
	comments *comments.Service
	inbox    *notifications.Service
}

func newInbox(db *sql.DB) *notifications.Service {
	repos := repository.NewPostgresStore(db)
	orgs := organizations.NewPostgresStore(db)
	return notifications.NewService(db, func(tx *sql.Tx) notifications.RepositoryAccess {
		return repository.NewService(repos.WithAccessTransaction(tx)).
			WithOrganizationAccess(organizations.NewService(orgs.WithAccessTransaction(tx)))
	})
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	db := postgrestest.NewSchema(t).Client.DB
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	t.Cleanup(cancel)
	repos := repository.NewService(repository.NewPostgresStore(db)).
		WithOrganizationAccess(organizations.NewService(organizations.NewPostgresStore(db)))
	refs := references.NewService(identity.NewService(identity.NewPostgresStore(db), identity.Argon2idHasher{}), repos)
	inbox := newInbox(db)
	return fixture{
		t: t, ctx: ctx, db: db, repos: repos, inbox: inbox,
		issues:   issues.NewService(repos, issues.NewPostgresStore(db).WithNotifications(inbox)).WithReferences(refs),
		comments: comments.NewService(repos, comments.NewPostgresStore(db).WithNotifications(inbox)).WithReferences(refs),
	}
}

func (f fixture) user(name string) repository.Principal {
	f.t.Helper()
	id := uuid.NewString()
	_, err := f.db.ExecContext(f.ctx, `
		INSERT INTO users (id, username, username_folded, email, password_hash)
		VALUES ($1, $2, $2, $2 || '@example.test', 'inbox-test')`, id, name)
	if err != nil {
		f.t.Fatal(err)
	}
	return repository.User(id, false)
}

func (f fixture) repo(owner repository.Principal, name string, visibility repository.Visibility) repository.Repository {
	f.t.Helper()
	row, err := f.repos.Create(f.ctx, repository.CreateInput{
		Actor: owner, OwnerID: owner.UserID, Name: name, Visibility: visibility,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

func (f fixture) issue(actor repository.Principal, repo repository.Repository, title, body string) issues.Issue {
	f.t.Helper()
	row, err := f.issues.Create(f.ctx, issues.CreateInput{Actor: actor, RepositoryID: repo.ID, Title: title, Body: body})
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

func (f fixture) comment(actor repository.Principal, issue issues.Issue, body string) comments.Comment {
	f.t.Helper()
	row, err := f.comments.Create(f.ctx, comments.CreateInput{
		Actor: actor, RepositoryID: issue.RepositoryID, IssueID: issue.ID, Body: body,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

func (f fixture) list(actor repository.Principal, unread bool) []notifications.Thread {
	f.t.Helper()
	page, err := f.inbox.List(f.ctx, actor, unread, 30, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	return page.Threads
}

func (f fixture) thread(actor repository.Principal, total, unread int64, latest notifications.Reason) notifications.Thread {
	f.t.Helper()
	rows := f.list(actor, false)
	if len(rows) != 1 || rows[0].Total != total || rows[0].Unread != unread || rows[0].Latest.Reason != latest {
		f.t.Fatalf("wanted one thread, %d total, %d unread, reason %s, got %+v", total, unread, latest, rows)
	}
	return rows[0]
}

func (f fixture) replay(event notifications.Event) {
	f.t.Helper()
	tx, err := f.db.BeginTx(f.ctx, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	if err := f.inbox.FanOut(f.ctx, tx, event); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
}

func TestIssueNotificationFanOutAndPersistedReadState(t *testing.T) {
	f := newFixture(t)
	// A fan-out and its repository checks must fit on the writer's connection.
	f.db.SetMaxOpenConns(1)
	owner, reader, participant := f.user("owner"), f.user("reader"), f.user("participant")
	repo := f.repo(owner, "public-notes", repository.VisibilityPublic)
	issue := f.issue(owner, repo, "An issue", "@reader and @reader and @owner")
	f.thread(reader, 1, 1, notifications.ReasonMentioned)
	if got := f.list(owner, false); len(got) != 0 {
		t.Fatalf("author received their own event: %+v", got)
	}
	f.comment(participant, issue, "First reply")
	f.thread(owner, 1, 1, notifications.ReasonAuthor)
	comment := f.comment(reader, issue, "@owner and @owner, also @participant")
	thread := f.thread(owner, 2, 2, notifications.ReasonMentioned)
	f.thread(participant, 1, 1, notifications.ReasonMentioned)
	event := notifications.Event{
		ID: comment.ID, IssueID: issue.ID, ActorID: reader.UserID, Action: notifications.CommentCreated,
		MentionIDs: []string{owner.UserID, owner.UserID, participant.UserID},
	}
	f.replay(event)
	if err := f.inbox.MarkRead(f.ctx, owner, thread.ID); err != nil {
		t.Fatal(err)
	}
	f.replay(event)

	// New service instances and database connections reread persisted state.
	f.db.SetMaxIdleConns(0)
	f.inbox = newInbox(f.db)
	f.thread(owner, 2, 0, notifications.ReasonMentioned)
	if got := f.list(owner, true); len(got) != 0 {
		t.Fatalf("read thread in unread results: %+v", got)
	}
	history, err := f.inbox.GetThread(f.ctx, owner, thread.ID, 1, 0)
	if err != nil || !history.HasMore || len(history.Events) != 1 || history.Events[0].ReadAt == nil {
		t.Fatalf("persisted first history page: %+v, %v", history, err)
	}
	history, err = f.inbox.GetThread(f.ctx, owner, thread.ID, 1, 1)
	if err != nil || history.HasMore || len(history.Events) != 1 || history.Events[0].ReadAt == nil {
		t.Fatalf("persisted second history page: %+v, %v", history, err)
	}
	f.thread(reader, 1, 1, notifications.ReasonMentioned)
	f.issue(owner, repo, "Second issue", "@reader")
	if got := f.list(reader, true); len(got) != 2 {
		t.Fatalf("inbox has %+v, want two unread threads", got)
	}
	if err := f.inbox.MarkAllRead(f.ctx, reader); err != nil {
		t.Fatal(err)
	}
	if got := f.list(reader, true); len(got) != 0 {
		t.Fatalf("unread after mark all: %+v", got)
	}
	f.thread(participant, 1, 1, notifications.ReasonMentioned)
}

func TestThreadSubscriptionModesAndMute(t *testing.T) {
	f := newFixture(t)
	owner, participant, spectator := f.user("owner"), f.user("participant"), f.user("spectator")
	repo := f.repo(owner, "subscription-notes", repository.VisibilityPublic)
	issue := f.issue(owner, repo, "An issue", "")
	target := notifications.Target{RepositoryID: repo.ID, Number: issue.Number}
	sub, err := f.inbox.GetSubscription(f.ctx, spectator, target)
	if err != nil || sub.Mode != notifications.ModeParticipating || sub.Muted {
		t.Fatalf("default subscription: %+v, %v", sub, err)
	}
	set := func(user repository.Principal, want notifications.Subscription, change notifications.Change) {
		t.Helper()
		got, err := f.inbox.SetSubscription(f.ctx, user, target, change)
		if err != nil || got != want {
			t.Fatalf("setting subscription: %+v, %v, want %+v", got, err, want)
		}
	}

	f.comment(participant, issue, "First reply")
	f.comment(owner, issue, "Another reply")
	f.thread(participant, 1, 1, notifications.ReasonCommented)
	if got := f.list(spectator, false); len(got) != 0 {
		t.Fatalf("nonparticipant received an unaddressed event: %+v", got)
	}

	all, ignore, participating := notifications.ModeAll, notifications.ModeIgnore, notifications.ModeParticipating
	set(spectator, notifications.Subscription{Mode: all}, notifications.Change{Mode: &all})
	set(participant, notifications.Subscription{Mode: ignore}, notifications.Change{Mode: &ignore})
	closeInput := issues.CloseInput{Actor: owner, RepositoryID: repo.ID, Number: issue.Number}
	if _, err := f.issues.Close(f.ctx, closeInput); err != nil {
		t.Fatal(err)
	}
	if got := f.thread(spectator, 1, 1, notifications.ReasonSubscribed); got.Latest.Action != audit.ActionIssueClosed {
		t.Fatalf("missing close: %+v", got)
	}

	muted := true
	set(spectator, notifications.Subscription{Mode: all, Muted: true}, notifications.Change{Muted: &muted})
	if _, err := f.issues.Reopen(f.ctx, issues.ReopenInput(closeInput)); err != nil {
		t.Fatal(err)
	}
	f.comment(owner, issue, "@spectator and @participant")
	f.thread(participant, 1, 1, notifications.ReasonCommented)
	f.thread(spectator, 1, 1, notifications.ReasonSubscribed)

	muted = false
	set(spectator, notifications.Subscription{Mode: all}, notifications.Change{Muted: &muted})
	set(spectator, notifications.Subscription{Mode: participating}, notifications.Change{Mode: &participating})
	f.comment(owner, issue, "Unaddressed")
	f.thread(spectator, 1, 1, notifications.ReasonSubscribed)
	f.comment(owner, issue, "@spectator")
	f.thread(spectator, 2, 2, notifications.ReasonMentioned)
}

func TestPrivateNotificationFanOutAndAccessRevocation(t *testing.T) {
	f := newFixture(t)
	owner, member, outsider := f.user("owner"), f.user("member"), f.user("outsider")
	repo := f.repo(owner, "private-notes", repository.VisibilityPrivate)
	grant := func(row repository.Repository, actor repository.Principal) {
		t.Helper()
		if _, err := f.repos.GrantAccess(f.ctx, repository.GrantInput{
			Actor: owner, RepoID: row.ID, UserID: actor.UserID, Role: repository.LevelRead,
		}); err != nil {
			t.Fatal(err)
		}
	}
	grant(repo, member)
	issue := f.issue(owner, repo, "Private activity", "@member @outsider")
	thread := f.thread(member, 1, 1, notifications.ReasonMentioned)

	// An already-resolved mention is not an authorization grant.
	f.replay(notifications.Event{
		ID: uuid.NewString(), IssueID: issue.ID, ActorID: owner.UserID,
		Action: notifications.CommentCreated, MentionIDs: []string{outsider.UserID},
	})
	grant(repo, outsider)
	if got := f.list(outsider, false); len(got) != 0 {
		t.Fatalf("new grant exposed earlier denied fan-out: %+v", got)
	}
	if _, err := f.inbox.GetThread(f.ctx, outsider, thread.ID, 30, 0); !errors.Is(err, notifications.ErrNotFound) {
		t.Fatalf("read another user's thread events: %v", err)
	}
	if err := f.repos.RevokeAccess(f.ctx, repository.RevokeInput{Actor: owner, RepoID: repo.ID, UserID: member.UserID}); err != nil {
		t.Fatal(err)
	}
	if got := f.list(member, false); len(got) != 0 {
		t.Fatalf("revoked inbox still contains private activity: %+v", got)
	}
	if err := f.inbox.MarkRead(f.ctx, member, thread.ID); !errors.Is(err, notifications.ErrNotFound) {
		t.Fatalf("mark revoked thread read: %v", err)
	}
	if err := f.inbox.MarkAllRead(f.ctx, member); err != nil {
		t.Fatal(err)
	}
	mode := notifications.ModeAll
	if _, err := f.inbox.SetSubscription(f.ctx, member, notifications.Target{ThreadID: thread.ID},
		notifications.Change{Mode: &mode}); !errors.Is(err, notifications.ErrNotFound) {
		t.Fatalf("subscribe without repository read: %v", err)
	}
	grant(repo, member)
	f.thread(member, 1, 1, notifications.ReasonMentioned)

	destination := f.repo(owner, "private-destination", repository.VisibilityPrivate)
	moved, err := f.issues.Transfer(f.ctx, issues.TransferInput{
		Actor: owner, RepositoryID: repo.ID, Number: issue.Number, DestinationRepositoryID: destination.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.list(member, false); len(got) != 0 {
		t.Fatalf("move to inaccessible repository exposed activity: %+v", got)
	}
	grant(destination, member)
	got := f.thread(member, 1, 1, notifications.ReasonMentioned)
	if got.ID != thread.ID || got.Repository != destination.Name || got.Number != moved.Issue.Number {
		t.Fatalf("move changed thread identity or kept old address: %+v", got)
	}
}
