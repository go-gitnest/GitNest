package actions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const eventWorkTimeout = 90 * time.Second

// EventWorker consumes the events committed by the ref journal and PR
// lifecycle. A lease keeps Git work outside a database transaction and
// allows another worker to resume after an interruption.
type EventWorker struct {
	db       *sql.DB
	producer *Producer
}

func NewEventWorker(db *sql.DB, producer *Producer) *EventWorker {
	return &EventWorker{db: db, producer: producer}
}

func (w *EventWorker) Run(ctx context.Context, recoverPushes func(context.Context) error) error {
	for ctx.Err() == nil {
		if err := recoverPushes(ctx); err != nil && ctx.Err() == nil {
			return err
		}
		for range 32 {
			worked, err := w.RunOne(ctx)
			if err != nil && ctx.Err() == nil {
				return err
			}
			if !worked || ctx.Err() != nil {
				break
			}
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return nil
}

func (w *EventWorker) RunOne(ctx context.Context) (bool, error) {
	var event Event
	var id, storageID string
	var leaseUntil time.Time
	err := w.db.QueryRowContext(ctx, `
		WITH candidate AS (
			SELECT id FROM workflow_events WHERE lease_until <= statement_timestamp()
			ORDER BY lease_until, created_at, id LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		UPDATE workflow_events e
		SET lease_until = statement_timestamp() + make_interval(secs => $1)
		FROM candidate c, repositories r
		WHERE e.id = c.id AND r.id = e.head_repository_id
		RETURNING e.id, e.lease_until, e.repository_id, e.head_repository_id, r.storage_id,
			e.event_name, e.idempotency_key, COALESCE(e.actor_id::text, ''), e.action,
			e.ref, e.base_ref, e.before_sha, e.head_sha, e.payload`,
		eventWorkTimeout.Seconds()+5).Scan(&id, &leaseUntil, &event.RepositoryID, &event.HeadRepositoryID,
		&storageID, &event.Name, &event.ID, &event.ActorID, &event.Action,
		&event.Ref, &event.BaseRef, &event.Before, &event.After, &event.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim workflow event: %w", err)
	}
	work, cancel := context.WithTimeout(ctx, eventWorkTimeout)
	defer cancel()
	switch event.Name {
	case EventPush:
		_, err = w.producer.Push(work, event.RepositoryID, storageID, event)
	case EventPullRequest:
		_, err = w.producer.PullRequest(work, event.RepositoryID, storageID, event)
	}
	if err != nil {
		return true, fmt.Errorf("admit workflow event: %w", err)
	}
	// The request key and immutable definition survive a crash between any
	// two writes above, including between a request and its materialized run.
	_, err = w.db.ExecContext(ctx, `DELETE FROM workflow_events WHERE id = $1 AND lease_until = $2`, id, leaseUntil)
	return true, err
}
