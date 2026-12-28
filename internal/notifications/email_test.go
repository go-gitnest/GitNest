package notifications

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestLinkSignerRejectsTamperedAndExpiredTokens(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	signer, err := NewLinkSigner("test-signing-key", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	signer.WithClock(func() time.Time { return now })
	token, err := signer.SignUnsubscribe("user-1", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	link, err := signer.VerifyUnsubscribe(token)
	if err != nil || link.UserID != "user-1" || link.ThreadID != "thread-1" {
		t.Fatalf("verified link = %+v, err = %v", link, err)
	}
	if _, err := signer.Verify(token[:len(token)-1] + "x"); !errors.Is(err, ErrInvalidLink) {
		t.Fatalf("tampered token error = %v, want ErrInvalidLink", err)
	}
	expired, err := signer.SignReplyAt("user-1", "thread-1", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := signer.VerifyReply(expired); !errors.Is(err, ErrExpiredLink) {
		t.Fatalf("expired token error = %v, want ErrExpiredLink", err)
	}
}

func TestLinkSignerReplyTokenCanCarryOnlyThreadScope(t *testing.T) {
	signer, err := NewLinkSigner([]byte("test-signing-key"), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	token, err := signer.SignReply("thread-1")
	if err != nil {
		t.Fatal(err)
	}
	link, err := signer.VerifyReply(token)
	if err != nil || link.ThreadID != "thread-1" || link.UserID != "" {
		t.Fatalf("reply link = %+v, err = %v", link, err)
	}
}

func TestDispatcherBackoffIsBounded(t *testing.T) {
	d := NewDispatcher(nil, nil).WithRetry(5, time.Second, 3*time.Second)
	if got := d.backoff(1); got != time.Second {
		t.Errorf("first backoff = %s, want 1s", got)
	}
	if got := d.backoff(2); got != 2*time.Second {
		t.Errorf("second backoff = %s, want 2s", got)
	}
	if got := d.backoff(5); got != 3*time.Second {
		t.Errorf("bounded backoff = %s, want 3s", got)
	}
	message := d.message([]outboxItem{{Username: "alice", Email: "alice@example.com", Repository: "repo", Title: "issue", Reason: "mentioned"}, {Username: "alice", Email: "alice@example.com", Repository: "repo", Title: "other", Reason: "commented"}})
	if !strings.Contains(message.Body, "2 new GitNest notifications") {
		t.Errorf("digest body = %q", message.Body)
	}
}
