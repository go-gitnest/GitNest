package webhooks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/buildinfo"
	"github.com/go-gitnest/GitNest/internal/webhooks/event"
	"golang.org/x/sync/errgroup"
)

const (
	requestTimeout = 10 * time.Second
	leaseDuration  = 45 * time.Second
	responseLimit  = 1024

	// A delivery, its retry snapshot and all attempts are retained for 30 days
	// from the event date. The worker deletes them in batches. Manual replay is
	// available for that same window and does not extend retention.
	retentionWindow = 30 * 24 * time.Hour
)

// RetryPolicy bounds the automatic retry cycle. Manual replay starts a new
// cycle using the original event bytes and GUID.
type RetryPolicy struct {
	MaxAttempts int
	Lifetime    time.Duration
	BaseDelay   time.Duration
	MaxDelay    time.Duration
}

func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{MaxAttempts: 6, Lifetime: 24 * time.Hour, BaseDelay: 10 * time.Second, MaxDelay: 15 * time.Minute}
}

func (p RetryPolicy) delay(attempt int, random float64) time.Duration {
	delay := p.BaseDelay
	for i := 1; i < attempt && delay < p.MaxDelay; i++ {
		delay = min(p.MaxDelay, delay+delay/2+delay/2)
	}
	// Equal jitter spreads retries over the upper half of the backoff window.
	return time.Duration(float64(delay) * (0.5 + random*0.5))
}

func RetryDelay(policy RetryPolicy, attempt int, random float64) time.Duration {
	return policy.delay(attempt, random)
}

type Worker struct {
	db      *sql.DB
	secrets *SecretCipher
	client  *http.Client
	retry   RetryPolicy
	now     func() time.Time
	jitter  func() float64
}

func NewWorker(db *sql.DB, secrets *SecretCipher, client *http.Client) *Worker {
	return &Worker{db: db, secrets: secrets, client: client, retry: DefaultRetryPolicy(), now: time.Now, jitter: rand.Float64}
}

func (w *Worker) Run(ctx context.Context, interval time.Duration) error {
	group, ctx := errgroup.WithContext(ctx)
	for range 4 {
		group.Go(func() error {
			for {
				processed, err := w.ProcessOnce(ctx)
				if err != nil {
					return err
				}
				if !processed {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(interval):
					}
				}
			}
		})
	}
	group.Go(func() error {
		for {
			if err := w.prune(ctx); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Hour):
			}
		}
	})
	return group.Wait()
}

type deliveryJob struct {
	id, subscriptionID, name, url, contentType, installationTarget, installationTargetID string
	version, attempt, cycleAttempts                                                      int
	started, cycleStarted                                                                time.Time
	guidInstallation                                                                     sql.NullInt64
	lifecycle, legacySHA1, allowed                                                       bool
	body, encryptedSecret                                                                []byte
	auditScope                                                                           audit.ScopeType
	auditScopeID                                                                         string
}

type result struct {
	status    int
	prefix    string
	errorCode string
	retry     bool
	duration  time.Duration
}

// ProcessOnce claims one job and records its outcome. The claim transaction
// ends before the HTTP request. An expired claim can be taken over, and its
// previous attempt is retained as interrupted.
func (w *Worker) ProcessOnce(ctx context.Context) (bool, error) {
	job, headers, secret, processed, err := w.claim(ctx)
	if err != nil || job == nil {
		return processed, err
	}
	defer clear(secret)
	var outcome result
	switch {
	case !job.allowed:
		outcome.errorCode = "subscription_access_revoked"
	case len(secret) == 0:
		outcome.errorCode = "signing_secret_unavailable"
	default:
		outcome = w.send(ctx, job, headers, secret)
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return true, w.finish(finishCtx, job, outcome)
}

func (w *Worker) claim(ctx context.Context) (*deliveryJob, map[string]string, []byte, bool, error) {
	now := w.now().UTC()
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, nil, false, err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, `
		SELECT d.id AS delivery_id FROM webhook_deliveries AS d JOIN webhook_subscriptions AS s ON s.id = d.subscription_id
		WHERE (d.state = 'delivering' AND d.lease_until <= $1) OR
		      (d.state = 'pending' AND d.next_attempt_at <= $1 AND NOT EXISTS (
		        SELECT 1 FROM webhook_deliveries AS busy WHERE busy.subscription_id = s.id AND busy.state = 'delivering'))
		ORDER BY d.next_attempt_at, d.id LIMIT 1 FOR UPDATE OF s, d SKIP LOCKED`, now).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, nil, false, err
	}
	job := &deliveryJob{id: id, started: now}
	var state string
	err = tx.QueryRowContext(ctx, `
		SELECT s.id AS subscription_id, e.name AS event_name, e.version AS event_version, s.target_url AS target_url,
		       d.content_type AS content_type, d.legacy_sha1 AS legacy_sha1, s.secret AS encrypted_secret,
		       d.state AS delivery_state, d.attempt_count AS attempt_count, d.cycle_attempts AS cycle_attempts,
		       d.cycle_started_at AS cycle_started_at, e.payload AS event_payload,
		       d.installation_number AS installation_number, e.installation_id IS NOT NULL AS lifecycle_event,
		       COALESCE(d.installation_target, '') AS installation_target,
		       COALESCE(d.installation_target_id::text, '') AS installation_target_id,
		       CASE WHEN s.repository_id IS NOT NULL THEN 'repository'
		            WHEN COALESCE(s.organization_id, app.owner_org_id) IS NOT NULL THEN 'organization' ELSE 'account' END AS audit_scope,
		       COALESCE(s.repository_id, s.organization_id, app.owner_org_id, app.owner_user_id)::text AS audit_scope_id,
		       EXISTS (SELECT 1 FROM webhook_subscriptions AS s`+event.RecipientJoins+`
		               WHERE s.id = d.subscription_id AND `+event.RecipientPredicate+`
		               AND i.id IS NOT DISTINCT FROM d.installation_id) AS still_authorized
		FROM webhook_deliveries AS d JOIN webhook_subscriptions AS s ON s.id = d.subscription_id
		JOIN webhook_events AS e ON e.id = d.event_id LEFT JOIN apps AS app ON app.id = s.app_id WHERE d.id = $1`, id).
		Scan(&job.subscriptionID, &job.name, &job.version, &job.url, &job.contentType, &job.legacySHA1, &job.encryptedSecret,
			&state, &job.attempt, &job.cycleAttempts, &job.cycleStarted, &job.body,
			&job.guidInstallation, &job.lifecycle, &job.installationTarget, &job.installationTargetID,
			&job.auditScope, &job.auditScopeID, &job.allowed)
	if err != nil {
		return nil, nil, nil, false, err
	}
	if state == "delivering" {
		_, err = tx.ExecContext(ctx, `UPDATE webhook_delivery_attempts SET finished_at = $3, error_code = 'interrupted'
			WHERE delivery_id = $1 AND attempt = $2 AND finished_at IS NULL`, id, job.attempt, now)
		if err != nil {
			return nil, nil, nil, false, err
		}
	}
	if job.cycleAttempts >= w.retry.MaxAttempts || !now.Before(job.cycleStarted.Add(w.retry.Lifetime)) {
		if err := terminal(ctx, tx, job, "retry_window_exhausted"); err != nil {
			return nil, nil, nil, false, err
		}
		return nil, nil, nil, true, tx.Commit()
	}
	job.attempt++
	job.cycleAttempts++
	var headers map[string]string
	var secret, digest []byte
	var size any
	if job.allowed {
		secret, _ = w.secrets.decrypt(job.subscriptionID, job.encryptedSecret)
		if job.guidInstallation.Valid && !job.lifecycle {
			job.body, err = event.AddInstallation(job.body, job.guidInstallation.Int64)
			if err != nil {
				return nil, nil, nil, false, err
			}
		}
		if job.contentType == ContentForm {
			job.body = []byte(url.Values{"payload": {string(job.body)}}.Encode())
		}
		hash := sha256.Sum256(job.body)
		digest, size = hash[:], len(job.body)
		headers = job.headers()
	}
	storedHeaders := headers
	if headers == nil {
		storedHeaders = map[string]string{}
	}
	metadata, err := json.Marshal(storedHeaders)
	if err != nil {
		return nil, nil, nil, false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE webhook_deliveries SET state = 'delivering', attempt_count = $2,
		cycle_attempts = $3, lease_until = $4 WHERE id = $1`, id, job.attempt, job.cycleAttempts, now.Add(leaseDuration))
	if err != nil {
		return nil, nil, nil, false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO webhook_delivery_attempts
		(delivery_id, attempt, request_headers, body_digest, body_size, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, id, job.attempt, metadata, digest, size, now)
	if err != nil {
		return nil, nil, nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, nil, false, err
	}
	return job, headers, secret, true, nil
}

func (job *deliveryJob) headers() map[string]string {
	headers := map[string]string{
		"Content-Type":          job.contentType,
		"User-Agent":            "GitNest/" + buildinfo.Current().Version,
		"X-GitHub-Event":        job.name,
		"X-GitHub-Delivery":     job.id,
		"X-GitHub-Hook-Version": strconv.Itoa(job.version),
	}
	if job.installationTarget != "" {
		headers["X-GitHub-Hook-Installation-Target-Type"] = job.installationTarget
		headers["X-GitHub-Hook-Installation-Target-ID"] = job.installationTargetID
	}
	return headers
}

func (w *Worker) send(ctx context.Context, job *deliveryJob, headers map[string]string, secret []byte) (out result) {
	start := time.Now()
	defer func() { out.duration = time.Since(start) }()
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, job.url, bytes.NewReader(job.body))
	if err != nil {
		return result{errorCode: "invalid_target"}
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	signatures := Sign(job.body, secret, job.legacySHA1)
	for name, value := range signatures {
		request.Header.Set(name, value)
	}
	response, err := w.client.Do(request)
	if err != nil {
		var network net.Error
		switch {
		case errors.Is(err, errTargetBlocked):
			return result{errorCode: "target_blocked"}
		case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
			return result{errorCode: "timeout", retry: true}
		default:
			return result{errorCode: "connection_error", retry: true}
		}
	}
	defer response.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, 4*responseLimit))
	out.status = response.StatusCode
	out.prefix = responsePrefix(raw, secret, signatures)
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		// The receiver accepted the delivery when it sent success headers.
		return out
	case response.StatusCode >= 500:
		out.errorCode, out.retry = "receiver_error", true
	case response.StatusCode >= 400:
		out.errorCode = "receiver_rejected"
	case readErr != nil:
		out.errorCode = "response_read_error"
	default:
		out.errorCode = "unexpected_status"
	}
	return out
}

var sensitiveResponse = regexp.MustCompile(`(?i)(authorization|bearer|token|password|secret|api[_ -]?key|sha(1|256)=)`)

func responsePrefix(raw, secret []byte, signatures map[string]string) string {
	if len(raw) == 0 || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return ""
	}
	// Remove the known signing material, including the form-encoded form.
	for _, value := range []string{string(secret), url.QueryEscape(string(secret)), hex.EncodeToString(secret)} {
		if value != "" {
			raw = bytes.ReplaceAll(raw, []byte(value), []byte("[redacted]"))
		}
	}
	for _, signature := range signatures {
		raw = bytes.ReplaceAll(raw, []byte(signature), []byte("[redacted]"))
	}
	raw = event.RedactTokens(raw)
	// A receiver can return arbitrary credential fields. Suppress the entire
	// snippet when it identifies itself as containing authentication material.
	if sensitiveResponse.Match(raw) {
		return "[redacted]"
	}
	prefix := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, string(raw))
	if len(prefix) <= responseLimit {
		return prefix
	}
	end := responseLimit
	for !utf8.RuneStart(prefix[end]) {
		end--
	}
	return prefix[:end]
}

func (w *Worker) finish(ctx context.Context, job *deliveryJob, out result) error {
	now := w.now().UTC()
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT d.id AS delivery_id FROM webhook_deliveries AS d
		WHERE d.id = $1 AND d.state = 'delivering' AND d.attempt_count = $2 FOR UPDATE`, job.id, job.attempt).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // A newer claim has already recorded this attempt as interrupted.
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE webhook_delivery_attempts SET response_status = NULLIF($3, 0),
		response_prefix = $4, error_code = $5, duration_ms = $6, finished_at = $7
		WHERE delivery_id = $1 AND attempt = $2`, id, job.attempt, out.status, out.prefix,
		out.errorCode, out.duration.Milliseconds(), now)
	if err != nil {
		return err
	}
	next := now.Add(w.retry.delay(job.cycleAttempts, w.jitter()))
	switch {
	case out.errorCode == "":
		_, err = tx.ExecContext(ctx, `UPDATE webhook_deliveries SET state = 'succeeded', lease_until = NULL WHERE id = $1`, id)
	case out.retry && job.cycleAttempts < w.retry.MaxAttempts && next.Before(job.cycleStarted.Add(w.retry.Lifetime)):
		_, err = tx.ExecContext(ctx, `UPDATE webhook_deliveries SET state = 'pending', next_attempt_at = $2, lease_until = NULL WHERE id = $1`, id, next)
	default:
		err = terminal(ctx, tx, job, out.errorCode)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func terminal(ctx context.Context, tx *sql.Tx, job *deliveryJob, reason string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE webhook_deliveries SET state = 'failed', lease_until = NULL WHERE id = $1`, job.id); err != nil {
		return err
	}
	return audit.Record(ctx, tx, audit.Event{Action: audit.ActionWebhookFailed, ActorKind: audit.ActorSystem,
		ScopeType: job.auditScope, ScopeID: job.auditScopeID, SubjectType: "webhook_delivery", SubjectID: job.id,
		Detail: map[string]any{"attempt": job.attempt, "reason": reason}})
}

func (w *Worker) prune(ctx context.Context) error {
	cutoff := w.now().UTC().Add(-retentionWindow)
	for {
		result, err := w.db.ExecContext(ctx, `DELETE FROM webhook_events WHERE id IN (
			SELECT id FROM webhook_events WHERE created_at < $1 ORDER BY created_at, id LIMIT 1000)`, cutoff)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count < 1000 {
			break
		}
	}
	_, err := w.db.ExecContext(ctx, `DELETE FROM webhook_subscriptions WHERE deleted_at < $1`, cutoff)
	return err
}
