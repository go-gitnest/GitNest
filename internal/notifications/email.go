package notifications

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/i18n"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// DigestMode controls how notification e-mail is grouped for one account.
type DigestMode string

const (
	DigestOff   DigestMode = "off"
	DigestDaily DigestMode = "daily"
)

// EmailSettings are the per-account e-mail delivery preferences. An absent row
// has these values, which keeps existing accounts opted in without a backfill.
type EmailSettings struct {
	Enabled    bool       `json:"enabled"`
	DigestMode DigestMode `json:"digest_mode"`
}

// EmailSettingsChange is a partial settings update used by the API and form.
type EmailSettingsChange struct {
	Enabled    *bool       `json:"enabled"`
	DigestMode *DigestMode `json:"digest_mode"`
}

var (
	ErrInvalidEmailSettings = errors.New("email settings are invalid")
	ErrInvalidLink          = errors.New("email link is not valid")
	ErrExpiredLink          = errors.New("email link has expired")
)

// GetEmailSettings returns the caller's e-mail preferences. Authorization is
// intentionally done here so every transport gets the same account boundary.
func (s *Service) GetEmailSettings(ctx context.Context, actor repository.Principal) (EmailSettings, error) {
	if actor.IsAnonymous() {
		return EmailSettings{}, ErrSignInRequired
	}
	var settings EmailSettings
	err := s.db.QueryRowContext(ctx, `
		SELECT is_enabled, digest_mode FROM user_email_settings WHERE user_id = $1`, actor.UserID).
		Scan(&settings.Enabled, &settings.DigestMode)
	if errors.Is(err, sql.ErrNoRows) {
		return EmailSettings{Enabled: true, DigestMode: DigestOff}, nil
	}
	if err != nil {
		return EmailSettings{}, fmt.Errorf("read e-mail settings: %w", err)
	}
	return settings, nil
}

// UpdateEmailSettings changes the caller's e-mail preferences atomically.
func (s *Service) UpdateEmailSettings(ctx context.Context, actor repository.Principal, change EmailSettingsChange) (EmailSettings, error) {
	if actor.IsAnonymous() {
		return EmailSettings{}, ErrSignInRequired
	}
	if change.Enabled == nil && change.DigestMode == nil {
		return EmailSettings{}, ErrInvalidEmailSettings
	}
	if change.DigestMode != nil && *change.DigestMode != DigestOff && *change.DigestMode != DigestDaily {
		return EmailSettings{}, ErrInvalidEmailSettings
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return EmailSettings{}, err
	}
	defer tx.Rollback()
	var settings EmailSettings
	err = tx.QueryRowContext(ctx, `
		INSERT INTO user_email_settings (user_id, is_enabled, digest_mode)
		VALUES ($1, COALESCE($2, TRUE), COALESCE($3, 'off'))
		ON CONFLICT (user_id) DO UPDATE
		SET is_enabled = COALESCE($2, user_email_settings.is_enabled),
		    digest_mode = COALESCE($3, user_email_settings.digest_mode),
		    updated_at = NOW()
		RETURNING is_enabled, digest_mode`, actor.UserID, change.Enabled, change.DigestMode).
		Scan(&settings.Enabled, &settings.DigestMode)
	if err != nil {
		return EmailSettings{}, fmt.Errorf("update e-mail settings: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return EmailSettings{}, err
	}
	return settings, nil
}

// SetEmailSettings is the complete-value convenience form used by callers
// that already loaded the current settings.
func (s *Service) SetEmailSettings(ctx context.Context, actor repository.Principal, settings EmailSettings) (EmailSettings, error) {
	return s.UpdateEmailSettings(ctx, actor, EmailSettingsChange{Enabled: &settings.Enabled, DigestMode: &settings.DigestMode})
}

// SignedLink is the verified scope carried by an e-mail action token.
type SignedLink struct {
	Purpose   string
	UserID    string
	ThreadID  string
	ExpiresAt time.Time
}

// LinkSigner creates and verifies short-lived e-mail action tokens. The key is
// supplied by startup configuration and is never persisted in the outbox.
type LinkSigner struct {
	key      []byte
	lifetime time.Duration
	now      func() time.Time
}

func NewLinkSigner(keyValue any, lifetime time.Duration) (*LinkSigner, error) {
	var key []byte
	switch value := keyValue.(type) {
	case []byte:
		key = value
	case string:
		key = []byte(value)
	default:
		return nil, errors.New("email link signing key has an invalid type")
	}
	if len(key) == 0 {
		return nil, errors.New("email link signing key is empty")
	}
	if lifetime <= 0 {
		return nil, errors.New("email link lifetime must be positive")
	}
	return &LinkSigner{key: append([]byte(nil), key...), lifetime: lifetime, now: time.Now}, nil
}

func (s *LinkSigner) SignUnsubscribe(userID, threadID string) (string, error) {
	return s.sign("unsubscribe", userID, threadID, s.now().Add(s.lifetime))
}

func (s *LinkSigner) SignReply(values ...string) (string, error) {
	userID, threadID, err := linkScope(values, false)
	if err != nil {
		return "", err
	}
	return s.sign("reply", userID, threadID, s.now().Add(s.lifetime))
}

func linkScope(values []string, requireUser bool) (string, string, error) {
	switch len(values) {
	case 1:
		if requireUser {
			return "", "", ErrInvalidLink
		}
		return "", values[0], nil
	case 2:
		if values[0] == "" && requireUser {
			return "", "", ErrInvalidLink
		}
		return values[0], values[1], nil
	default:
		return "", "", ErrInvalidLink
	}
}

func (s *LinkSigner) SignUnsubscribeAt(userID, threadID string, expiresAt time.Time) (string, error) {
	return s.sign("unsubscribe", userID, threadID, expiresAt)
}

func (s *LinkSigner) SignReplyAt(userID, threadID string, expiresAt time.Time) (string, error) {
	return s.sign("reply", userID, threadID, expiresAt)
}

func (s *LinkSigner) WithClock(now func() time.Time) *LinkSigner {
	if now != nil {
		s.now = now
	}
	return s
}

func (s *LinkSigner) VerifyUnsubscribe(token string) (SignedLink, error) {
	link, err := s.Verify(token)
	if err != nil || link.Purpose != "unsubscribe" {
		if err != nil {
			return SignedLink{}, err
		}
		return SignedLink{}, ErrInvalidLink
	}
	return link, nil
}

func (s *LinkSigner) VerifyReply(token string) (SignedLink, error) {
	link, err := s.Verify(token)
	if err != nil || link.Purpose != "reply" {
		if err != nil {
			return SignedLink{}, err
		}
		return SignedLink{}, ErrInvalidLink
	}
	return link, nil
}

func (s *LinkSigner) sign(purpose, userID, threadID string, expiresAt time.Time) (string, error) {
	if threadID == "" || expiresAt.IsZero() || (purpose == "unsubscribe" && userID == "") {
		return "", ErrInvalidLink
	}
	payload := strings.Join([]string{"v1", purpose, userID, threadID, strconv.FormatInt(expiresAt.Unix(), 10)}, "|")
	encoded := base64.RawURLEncoding.EncodeToString([]byte(payload))
	h := hmac.New(sha256.New, s.key)
	_, _ = h.Write([]byte(encoded))
	return encoded + "." + base64.RawURLEncoding.EncodeToString(h.Sum(nil)), nil
}

func (s *LinkSigner) Verify(token string) (SignedLink, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return SignedLink{}, ErrInvalidLink
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return SignedLink{}, ErrInvalidLink
	}
	h := hmac.New(sha256.New, s.key)
	_, _ = h.Write([]byte(parts[0]))
	if !hmac.Equal(signature, h.Sum(nil)) {
		return SignedLink{}, ErrInvalidLink
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return SignedLink{}, ErrInvalidLink
	}
	fields := strings.Split(string(payload), "|")
	if len(fields) != 5 || fields[0] != "v1" || (fields[1] != "unsubscribe" && fields[1] != "reply") || (fields[1] == "unsubscribe" && fields[2] == "") || fields[3] == "" {
		return SignedLink{}, ErrInvalidLink
	}
	expiresUnix, err := strconv.ParseInt(fields[4], 10, 64)
	if err != nil {
		return SignedLink{}, ErrInvalidLink
	}
	expires := time.Unix(expiresUnix, 0)
	if !expires.After(s.now()) {
		return SignedLink{}, ErrExpiredLink
	}
	return SignedLink{Purpose: fields[1], UserID: fields[2], ThreadID: fields[3], ExpiresAt: expires}, nil
}

func (s *LinkSigner) UnsubscribeLink(baseURL, userID, threadID string) (string, error) {
	token, err := s.SignUnsubscribe(userID, threadID)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(baseURL, "/") + "/email/unsubscribe?" + url.Values{"token": {token}}.Encode(), nil
}

func (s *LinkSigner) ReplyLink(baseURL string, values ...string) (string, error) {
	token, err := s.SignReply(values...)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(baseURL, "/") + "/email/reply?" + url.Values{"token": {token}}.Encode(), nil
}

// UnsubscribeToken applies only the user and thread scope carried by a valid
// token. It does not use a session and therefore works from an e-mail client.
func (s *Service) UnsubscribeToken(ctx context.Context, signer *LinkSigner, token string) error {
	if signer == nil {
		return ErrInvalidLink
	}
	link, err := signer.Verify(token)
	if err != nil || link.Purpose != "unsubscribe" {
		if err != nil {
			return err
		}
		return ErrInvalidLink
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var issueID string
	err = tx.QueryRowContext(ctx, `SELECT issue_id FROM notification_threads WHERE public_id = $1`, link.ThreadID).Scan(&issueID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidLink
	}
	if err != nil {
		return err
	}
	var userExists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, link.UserID).Scan(&userExists); err != nil {
		return err
	}
	if !userExists {
		return ErrInvalidLink
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO thread_subscriptions (issue_id, user_id, mode, is_muted)
		VALUES ($1, $2, 'ignore', FALSE)
		ON CONFLICT (issue_id, user_id) DO UPDATE SET mode = 'ignore'`, issueID, link.UserID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// EmailMessage is the transport-neutral message sent by the dispatcher.
type EmailMessage struct {
	To      string
	From    string
	Subject string
	Body    string
}

// EmailSender is deliberately small so delivery tests never open a network
// connection.
type EmailSender interface {
	Send(context.Context, EmailMessage) error
}

type outboxItem struct {
	ID, UserID, Email, Username, ThreadID, Action, Reason, Title, Repository string
	Number, Attempts                                                         int64
	CreatedAt                                                                time.Time
}

// Dispatcher claims due rows and delivers them with bounded retries.
type Dispatcher struct {
	db          *sql.DB
	sender      EmailSender
	signer      *LinkSigner
	publicURL   string
	now         func() time.Time
	maxAttempts int64
	baseBackoff time.Duration
	maxBackoff  time.Duration
	batchSize   int
}

func NewDispatcher(db *sql.DB, sender EmailSender) *Dispatcher {
	return &Dispatcher{db: db, sender: sender, now: time.Now, maxAttempts: 5,
		baseBackoff: time.Minute, maxBackoff: time.Hour, batchSize: 100}
}

func (d *Dispatcher) WithSigner(signer *LinkSigner, publicURL string) *Dispatcher {
	d.signer, d.publicURL = signer, strings.TrimRight(publicURL, "/")
	return d
}

func (d *Dispatcher) WithRetry(maxAttempts int, base, maximum time.Duration) *Dispatcher {
	if maxAttempts > 0 {
		d.maxAttempts = int64(maxAttempts)
	}
	if base > 0 {
		d.baseBackoff = base
	}
	if maximum > 0 {
		d.maxBackoff = maximum
	}
	return d
}

func (d *Dispatcher) WithClock(now func() time.Time) *Dispatcher {
	if now != nil {
		d.now = now
	}
	return d
}

// DispatchOnce processes at most one account batch and returns the number of
// outbox rows completed or moved to retry/dead-letter state.
func (d *Dispatcher) DispatchOnce(ctx context.Context) (int, error) {
	if d.sender == nil {
		return 0, errors.New("e-mail sender is not configured")
	}
	items, err := d.claim(ctx)
	if err != nil || len(items) == 0 {
		return 0, err
	}
	message := d.message(items)
	if err := d.sender.Send(ctx, message); err != nil {
		if updateErr := d.failed(ctx, items, err); updateErr != nil {
			return 0, updateErr
		}
		return len(items), nil
	}
	if err := d.sent(ctx, items); err != nil {
		return 0, err
	}
	return len(items), nil
}

func (d *Dispatcher) claim(ctx context.Context) ([]outboxItem, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// A crashed worker leaves a sending row. The lease is deliberately bounded
	// so a restart can recover it without a separate sweeper job.
	_, _ = tx.ExecContext(ctx, `
		UPDATE email_outbox SET state = 'failed', next_attempt_at = NOW(), last_error = 'delivery lease expired', locked_at = NULL
		WHERE state = 'sending' AND locked_at < NOW() - INTERVAL '10 minutes'`)
	var userID, digest string
	err = tx.QueryRowContext(ctx, `
		SELECT o.user_id, COALESCE(s.digest_mode, 'off')
		FROM email_outbox o
		JOIN users u ON u.id = o.user_id AND u.status = 'active'
		LEFT JOIN user_email_settings s ON s.user_id = o.user_id
		LEFT JOIN thread_subscriptions ts ON ts.issue_id = o.issue_id AND ts.user_id = o.user_id
		WHERE o.state IN ('pending', 'failed') AND o.next_attempt_at <= NOW()
		  AND COALESCE(s.is_enabled, TRUE)
		  AND COALESCE(ts.mode, 'participating') <> 'ignore'
		  AND NOT COALESCE(ts.is_muted, FALSE)
		ORDER BY o.next_attempt_at, o.created_at, o.id
		LIMIT 1 FOR UPDATE OF o SKIP LOCKED`).Scan(&userID, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	limit := 1
	if digest == string(DigestDaily) {
		limit = d.batchSize
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT o.id, o.user_id, u.email, u.username, t.public_id, o.action, o.reason,
		       i.title, r.name, i.number, o.attempts, o.created_at
		FROM email_outbox o
		JOIN users u ON u.id = o.user_id
		JOIN notification_threads t ON t.issue_id = o.issue_id
		JOIN issues i ON i.id = o.issue_id
		JOIN repositories r ON r.id = i.repository_id
		LEFT JOIN user_email_settings s ON s.user_id = o.user_id
		LEFT JOIN thread_subscriptions ts ON ts.issue_id = o.issue_id AND ts.user_id = o.user_id
		WHERE o.user_id = $1 AND u.status = 'active' AND o.state IN ('pending', 'failed') AND o.next_attempt_at <= NOW()
		  AND COALESCE(s.is_enabled, TRUE)
		  AND COALESCE(ts.mode, 'participating') <> 'ignore'
		  AND NOT COALESCE(ts.is_muted, FALSE)
		ORDER BY o.next_attempt_at, o.created_at, o.id
		LIMIT $2 FOR UPDATE OF o SKIP LOCKED`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []outboxItem
	for rows.Next() {
		var item outboxItem
		if err := rows.Scan(&item.ID, &item.UserID, &item.Email, &item.Username, &item.ThreadID,
			&item.Action, &item.Reason, &item.Title, &item.Repository, &item.Number, &item.Attempts, &item.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range items {
		if _, err := tx.ExecContext(ctx, `
			UPDATE email_outbox SET state = 'sending', attempts = attempts + 1, locked_at = NOW()
			WHERE id = $1`, items[i].ID); err != nil {
			return nil, err
		}
		items[i].Attempts++
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return items, nil
}

func (d *Dispatcher) sent(ctx context.Context, items []outboxItem) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, item := range items {
		if _, err := tx.ExecContext(ctx, `UPDATE email_outbox SET state = 'sent', sent_at = NOW(), locked_at = NULL, last_error = NULL WHERE id = $1 AND state = 'sending'`, item.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *Dispatcher) failed(ctx context.Context, items []outboxItem, cause error) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	message := truncateError(cause.Error())
	for _, item := range items {
		state := "failed"
		var next any = d.now().Add(d.backoff(item.Attempts))
		if item.Attempts >= d.maxAttempts {
			state = "dead"
			next = d.now()
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE email_outbox SET state = $2, next_attempt_at = $3, last_error = $4, locked_at = NULL
			WHERE id = $1 AND state = 'sending'`, item.ID, state, next, message); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *Dispatcher) backoff(attempt int64) time.Duration {
	backoff := d.baseBackoff
	for i := int64(1); i < attempt; i++ {
		if backoff >= d.maxBackoff/2 {
			return d.maxBackoff
		}
		backoff *= 2
	}
	if backoff > d.maxBackoff {
		return d.maxBackoff
	}
	return backoff
}

func (d *Dispatcher) message(items []outboxItem) EmailMessage {
	// The outbox carries no per-account locale, so the e-mail reads the
	// instance default catalogue; the strings still resolve through the
	// catalogue rather than living here, so a locale on the outbox row is
	// the only change a translated e-mail needs.
	catalogue := i18n.Default()
	first := items[0]
	var body strings.Builder
	fmt.Fprintf(&body, "%s\n\n", catalogue.T(i18n.IDNotificationsEmailGreeting, first.Username))
	subject := catalogue.T(i18n.IDNotificationsEmailSubjectOne)
	if len(items) == 1 {
		fmt.Fprintln(&body, catalogue.T(i18n.IDNotificationsEmailSingle, first.Repository, first.Title, first.Reason))
	} else {
		subject = catalogue.T(i18n.IDNotificationsEmailSubjectMany)
		fmt.Fprintln(&body, catalogue.T(i18n.IDNotificationsEmailMany, len(items)))
		for _, item := range items {
			fmt.Fprintln(&body, catalogue.T(i18n.IDNotificationsEmailItem, item.Repository, item.Title, item.Reason))
		}
	}
	for _, item := range items {
		if d.publicURL == "" {
			continue
		}
		if d.signer != nil {
			if reply, err := d.signer.ReplyLink(d.publicURL, item.UserID, item.ThreadID); err == nil {
				fmt.Fprintln(&body, catalogue.T(i18n.IDNotificationsEmailReplyLink, reply))
			}
			if unsubscribe, err := d.signer.UnsubscribeLink(d.publicURL, item.UserID, item.ThreadID); err == nil {
				fmt.Fprintln(&body, catalogue.T(i18n.IDNotificationsEmailUnsubscribe, unsubscribe))
			}
		}
	}
	if d.publicURL != "" {
		fmt.Fprintf(&body, "\n%s\n", catalogue.T(i18n.IDNotificationsEmailInbox, d.publicURL))
	}
	return EmailMessage{To: first.Email, Subject: subject, Body: body.String()}
}

func truncateError(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 1024 {
		return value[:1024]
	}
	return value
}

// Run polls the durable outbox until the worker context is cancelled.
func (d *Dispatcher) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	for {
		if _, err := d.DispatchOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}
