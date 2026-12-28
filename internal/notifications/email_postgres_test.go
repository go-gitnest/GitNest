package notifications_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/issues"
	"github.com/go-gitnest/GitNest/internal/notifications"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type fakeEmailSender struct {
	messages []notifications.EmailMessage
	err      error
}

func issuesCreate(actor repository.Principal, repositoryID, title, body string) issues.CreateInput {
	return issues.CreateInput{Actor: actor, RepositoryID: repositoryID, Title: title, Body: body}
}

func (f *fakeEmailSender) Send(_ context.Context, message notifications.EmailMessage) error {
	f.messages = append(f.messages, message)
	return f.err
}

func TestOutboxCreationRespectsEmailSettings(t *testing.T) {
	f := newFixture(t)
	owner, reader := f.user("outbox-owner"), f.user("outbox-reader")
	repo := f.repo(owner, "outbox-notes", repository.VisibilityPublic)
	if _, err := f.issues.Create(f.ctx, issuesCreate(owner, repo.ID, "First", "@outbox-reader")); err != nil {
		t.Fatal(err)
	}
	var notificationsCount, outboxCount int
	if err := f.db.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM notifications WHERE user_id = $1`, reader.UserID).Scan(&notificationsCount); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM email_outbox WHERE user_id = $1`, reader.UserID).Scan(&outboxCount); err != nil {
		t.Fatal(err)
	}
	if notificationsCount != 1 || outboxCount != 1 {
		t.Fatalf("notification/outbox counts = %d/%d, want 1/1", notificationsCount, outboxCount)
	}
	disabled := false
	if _, err := f.inbox.UpdateEmailSettings(f.ctx, reader, notifications.EmailSettingsChange{Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.issues.Create(f.ctx, issuesCreate(owner, repo.ID, "Second", "@outbox-reader")); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM email_outbox WHERE user_id = $1`, reader.UserID).Scan(&outboxCount); err != nil {
		t.Fatal(err)
	}
	if outboxCount != 1 {
		t.Fatalf("disabled account has %d outbox rows, want 1", outboxCount)
	}
}

func TestDispatcherDigestRetryAndDeadLetter(t *testing.T) {
	f := newFixture(t)
	owner, reader := f.user("digest-owner"), f.user("digest-reader")
	repo := f.repo(owner, "digest-notes", repository.VisibilityPublic)
	daily := notifications.DigestDaily
	if _, err := f.inbox.UpdateEmailSettings(f.ctx, reader, notifications.EmailSettingsChange{DigestMode: &daily}); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"First", "Second"} {
		if _, err := f.issues.Create(f.ctx, issuesCreate(owner, repo.ID, title, "@digest-reader")); err != nil {
			t.Fatal(err)
		}
	}
	sender := &fakeEmailSender{}
	dispatcher := notifications.NewDispatcher(f.db, sender)
	if count, err := dispatcher.DispatchOnce(f.ctx); err != nil || count != 2 {
		t.Fatalf("digest dispatch = %d, %v, want two rows", count, err)
	}
	if len(sender.messages) != 1 || !strings.Contains(sender.messages[0].Body, "2 new GitNest notifications") {
		t.Fatalf("digest messages = %+v", sender.messages)
	}

	if _, err := f.issues.Create(f.ctx, issuesCreate(owner, repo.ID, "Retry", "@digest-reader")); err != nil {
		t.Fatal(err)
	}
	sender.err = errors.New("temporary mail failure")
	now := time.Now()
	dispatcher.WithRetry(2, time.Second, time.Second).WithClock(func() time.Time { return now })
	if _, err := dispatcher.DispatchOnce(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(f.ctx, `UPDATE email_outbox SET next_attempt_at = NOW() WHERE state = 'failed' AND user_id = $1`, reader.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatcher.DispatchOnce(f.ctx); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := f.db.QueryRowContext(f.ctx, `SELECT state FROM email_outbox WHERE user_id = $1 AND action = 'issue.created' AND issue_id = (SELECT id FROM issues WHERE title = 'Retry')`, reader.UserID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "dead" {
		t.Fatalf("retry state = %q, want dead", state)
	}
}

func TestSignedUnsubscribeChangesOnlyItsThread(t *testing.T) {
	f := newFixture(t)
	owner, reader := f.user("link-owner"), f.user("link-reader")
	repo := f.repo(owner, "link-notes", repository.VisibilityPublic)
	f.issue(owner, repo, "Thread", "@link-reader")
	page, err := f.inbox.List(f.ctx, reader, false, 30, 0)
	if err != nil || len(page.Threads) != 1 {
		t.Fatalf("threads = %+v, err = %v", page, err)
	}
	signer, err := notifications.NewLinkSigner("link-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	token, err := signer.SignUnsubscribe(reader.UserID, page.Threads[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.inbox.UnsubscribeToken(f.ctx, signer, token); err != nil {
		t.Fatal(err)
	}
	sub, err := f.inbox.GetSubscription(f.ctx, reader, notifications.Target{ThreadID: page.Threads[0].ID})
	if err != nil || sub.Mode != notifications.ModeIgnore {
		t.Fatalf("subscription = %+v, err = %v", sub, err)
	}
}
