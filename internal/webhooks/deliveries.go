package webhooks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/google/uuid"
)

type Attempt struct {
	SubscriptionID string
	DeliveryID     string
	EventName      string
	EventVersion   int
	State          string
	Number         int
	Headers        map[string]string
	BodyDigest     string
	BodySize       int
	ResponseStatus *int
	ResponsePrefix string
	Error          string
	DurationMS     *int64
	CreatedAt      time.Time
	FinishedAt     *time.Time
	NextAttemptAt  time.Time
}

const deliveryFilter = `FROM webhook_deliveries AS d
	JOIN webhook_events AS e ON e.id = d.event_id
	LEFT JOIN webhook_delivery_attempts AS a ON a.delivery_id = d.id
	WHERE d.subscription_id = $1 AND ($2 = '' OR d.state = $2)
	  AND ($3::text = '' OR d.id = NULLIF($3, '')::uuid)`

func (s *Service) ListDeliveries(ctx context.Context, actor Actor, scope Scope, subscription, delivery, state string, limit, offset int) ([]Attempt, int, error) {
	if _, err := s.Get(ctx, actor, scope, subscription); err != nil {
		return nil, 0, err
	}
	if delivery != "" {
		if _, err := uuid.Parse(delivery); err != nil {
			return nil, 0, ErrNotFound
		}
	}
	switch state {
	case "", "pending", "delivering", "succeeded", "failed":
	default:
		return nil, 0, ValidationError{"status", "unknown delivery status"}
	}
	var total int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) AS total `+deliveryFilter, subscription, state, delivery).Scan(&total)
	if err != nil {
		return nil, 0, err
	}
	if total == 0 && delivery != "" {
		return nil, 0, ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `SELECT d.subscription_id AS subscription_id, d.id AS delivery_id,
		e.name AS event_name, e.version AS event_version, d.state AS state, COALESCE(a.attempt, 0) AS attempt,
		COALESCE(a.request_headers, '{}'::jsonb) AS request_headers, COALESCE(encode(a.body_digest, 'hex'), '') AS body_digest,
		COALESCE(a.body_size, 0) AS body_size, a.response_status AS response_status,
		COALESCE(a.response_prefix, '') AS response_prefix, COALESCE(a.error_code, '') AS error_code,
		a.duration_ms AS duration_ms, COALESCE(a.created_at, d.created_at) AS created_at, a.finished_at AS finished_at,
		d.next_attempt_at AS next_attempt_at `+deliveryFilter+`
		ORDER BY d.created_at DESC, d.id DESC, a.attempt DESC LIMIT $4 OFFSET $5`, subscription, state, delivery, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	result := []Attempt{}
	for rows.Next() {
		var attempt Attempt
		var headers []byte
		err := rows.Scan(&attempt.SubscriptionID, &attempt.DeliveryID, &attempt.EventName, &attempt.EventVersion,
			&attempt.State, &attempt.Number, &headers, &attempt.BodyDigest, &attempt.BodySize,
			&attempt.ResponseStatus, &attempt.ResponsePrefix, &attempt.Error, &attempt.DurationMS, &attempt.CreatedAt,
			&attempt.FinishedAt, &attempt.NextAttemptAt)
		if err != nil {
			return nil, 0, err
		}
		if err := json.Unmarshal(headers, &attempt.Headers); err != nil {
			return nil, 0, err
		}
		result = append(result, attempt)
	}
	return result, total, rows.Err()
}

const maxBatchRedelivery = 100

// Redeliver schedules a completed delivery, or a bounded batch of failed
// deliveries when delivery is empty. Retaining the attempt counter preserves
// the history and using the same row preserves the GUID and payload.
func (s *Service) Redeliver(ctx context.Context, actor Actor, scope Scope, subscription, delivery string, req audit.RequestContext) (int, error) {
	sub, err := s.Get(ctx, actor, scope, subscription)
	if err != nil {
		return 0, err
	}
	record, err := s.authorize(ctx, actor, sub.Scope, req)
	if err != nil {
		return 0, err
	}
	record.Action, record.SubjectType = audit.ActionWebhookRedelivery, "webhook_delivery"
	if delivery != "" {
		if _, err := uuid.Parse(delivery); err != nil {
			return 0, ErrNotFound
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT active FROM webhook_subscriptions
		WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, sub.ID).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if !active {
		return 0, ValidationError{"active", "enable the webhook subscription before redelivery"}
	}
	now := time.Now().UTC()
	if delivery != "" {
		var state string
		err := tx.QueryRowContext(ctx, `SELECT state FROM webhook_deliveries
			WHERE id = $1 AND subscription_id = $2 AND created_at >= $3 FOR UPDATE`, delivery, sub.ID,
			now.Add(-retentionWindow)).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		if err != nil {
			return 0, err
		}
		if state == "pending" || state == "delivering" {
			return 0, ErrConflict
		}
	}
	rows, err := tx.QueryContext(ctx, `WITH candidates AS (
		SELECT d.id FROM webhook_deliveries AS d
		WHERE d.subscription_id = $1 AND d.created_at >= $3 AND
		      (($2::text = '' AND d.state = 'failed') OR d.id = NULLIF($2, '')::uuid)
		ORDER BY d.created_at DESC, d.id DESC LIMIT $4 FOR UPDATE
	)
	UPDATE webhook_deliveries AS d SET state = 'pending', cycle_attempts = 0,
	       next_attempt_at = $5, cycle_started_at = $5, lease_until = NULL
	FROM candidates AS c WHERE c.id = d.id RETURNING d.id AS delivery_id`, sub.ID, delivery,
		now.Add(-retentionWindow), maxBatchRedelivery, now)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		record.SubjectID = id
		if err := audit.Record(ctx, tx, record); err != nil {
			return 0, err
		}
	}
	return len(ids), tx.Commit()
}
