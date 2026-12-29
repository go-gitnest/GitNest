package gittransport

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/go-gitnest/GitNest/internal/webhooks/event"
	"github.com/google/uuid"
)

// PushEvents journals candidate ref updates before receive-pack can apply
// them. The journal is removed in the same transaction that enqueues the
// verified ref changes. Both transports and recovery share a per-repository
// session lock. No SQL transaction spans a Git command.
type PushEvents struct {
	db     *sql.DB
	layout *storage.Layout
	refs   *platformgit.Runner
}

func NewPushEvents(db *sql.DB, layout *storage.Layout, gitBinary string) (*PushEvents, error) {
	// SSH receive-pack is already serving its advertisement when the command
	// section arrives. Ref reads need their own slots in order to make progress.
	refs, err := platformgit.NewRunner(gitBinary, layout, 8)
	if err != nil {
		return nil, err
	}
	return &PushEvents{db: db, layout: layout, refs: refs}, nil
}

type pushIntent struct {
	id, senderID, senderAppID string
	commands                  []RefCommand
}

// Begin starts a push journal and returns its completion callback. Invoke it
// after receive-pack exits, including on error or cancellation, since a
// multi-ref push can commit a subset of its commands.
func (p *PushEvents) Begin(ctx context.Context, repo repository.Repository, actor repository.Principal, commands []RefCommand) (func() error, error) {
	if len(commands) == 0 {
		return func() error { return nil }, nil
	}
	path, err := p.layout.RepositoryPath(repo.StorageID)
	if err != nil {
		return nil, err
	}
	conn, err := p.lock(ctx, repo.ID, false)
	if err != nil {
		return nil, err
	}
	release := true
	defer func() {
		if release {
			unlockPush(conn, repo.ID)
		}
	}()
	if err := p.reconcile(ctx, conn, repo.ID, path); err != nil {
		return nil, err
	}
	refs, err := p.readRefs(ctx, path, commands)
	if err != nil {
		return nil, err
	}
	pending := make([]RefCommand, 0, len(commands))
	for _, command := range commands {
		if strings.EqualFold(command.OldValue, command.NewValue) {
			continue
		}
		if matchesOID(refs[command.Ref], command.OldValue) {
			pending = append(pending, command)
		}
	}
	if len(pending) == 0 {
		return func() error { return nil }, nil
	}
	data, err := json.Marshal(pending)
	if err != nil {
		return nil, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}
	appID, _ := actor.ApplicationAuthor()
	_, err = conn.ExecContext(ctx, `INSERT INTO webhook_push_journal
		(repository_id, id, sender_id, sender_app_id, commands)
		VALUES ($1, $2, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, $5)`, repo.ID, id, actor.UserID, appID, data)
	if err != nil {
		return nil, err
	}
	release = false
	return func() error {
		defer unlockPush(conn, repo.ID)
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		return p.reconcile(finish, conn, repo.ID, path)
	}, nil
}

func (p *PushEvents) lock(ctx context.Context, repoID string, try bool) (*sql.Conn, error) {
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if try {
		var locked bool
		err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 43012)) AS locked`, repoID).Scan(&locked)
		if err == nil && !locked {
			_ = conn.Close()
			return nil, nil
		}
	} else {
		_, err = conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 43012))`, repoID)
	}
	if err != nil {
		// Cancellation can race the lock acquisition. Discard the session so
		// an uncertain lock cannot be returned to the connection pool.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func unlockPush(conn *sql.Conn, repoID string) {
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var released bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 43012)) AS released`,
		repoID).Scan(&released); err != nil || !released {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
}

func (p *PushEvents) reconcile(ctx context.Context, conn *sql.Conn, repoID, path string) error {
	var intent pushIntent
	var data []byte
	err := conn.QueryRowContext(ctx, `SELECT id AS push_id, COALESCE(sender_id::text, '') AS sender_id,
		COALESCE(sender_app_id::text, '') AS sender_app_id, commands AS commands
		FROM webhook_push_journal WHERE repository_id = $1`, repoID).
		Scan(&intent.id, &intent.senderID, &intent.senderAppID, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &intent.commands); err != nil {
		return err
	}
	refs, err := p.readRefs(ctx, path, intent.commands)
	if err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, command := range intent.commands {
		if !matchesOID(refs[command.Ref], command.NewValue) {
			continue
		}
		if err := enqueuePush(ctx, tx, repoID, intent, command); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM webhook_push_journal WHERE repository_id = $1 AND id = $2`, repoID, intent.id); err != nil {
		return err
	}
	return tx.Commit()
}

func matchesOID(actual, wanted string) bool {
	if IsZeroObjectID(wanted) {
		return actual == ""
	}
	return strings.EqualFold(actual, wanted)
}

func (p *PushEvents) readRefs(ctx context.Context, path string, commands []RefCommand) (map[string]string, error) {
	options := []string{"--format=%(objectname) %(refname)", "--"}
	for _, command := range commands {
		if err := ValidateRefCommand(command); err != nil {
			return nil, err
		}
		options = append(options, command.Ref)
	}
	var output bytes.Buffer
	_, err := p.refs.Run(ctx, platformgit.Request{Service: platformgit.ServiceForEachRef, RepositoryPath: path,
		Options: options, Stdout: &output,
		Limits: platformgit.Limits{Timeout: 5 * time.Second, MaxCapturedBytes: 1 << 20}})
	if err != nil {
		return nil, err
	}
	refs := make(map[string]string, len(commands))
	for line := range strings.SplitSeq(strings.TrimSpace(output.String()), "\n") {
		oid, ref, found := strings.Cut(line, " ")
		if found {
			refs[ref] = oid
		}
	}
	return refs, nil
}

func enqueuePush(ctx context.Context, tx *sql.Tx, repoID string, intent pushIntent, command RefCommand) error {
	created, deleted := IsZeroObjectID(command.OldValue), command.Deleted()
	change := event.Occurrence{Name: event.EventPush, Key: intent.id + ":" + command.Ref, RepositoryID: repoID,
		SenderID: intent.senderID, SenderAppID: intent.senderAppID}
	payload := event.PushPayload{Ref: command.Ref, Before: command.OldValue, After: command.NewValue,
		Created: created, Deleted: deleted, Commits: []event.PushCommit{}}
	if !deleted && strings.HasPrefix(command.Ref, "refs/heads/") {
		payload.Commits = append(payload.Commits, event.PushCommit{ID: command.NewValue})
	}
	if err := event.Enqueue(ctx, tx, change, payload); err != nil {
		return err
	}
	if !created && !deleted {
		return nil
	}
	change.Action = "created"
	if deleted {
		change.Action = "deleted"
	}
	ref := event.RefPayload{}
	switch {
	case strings.HasPrefix(command.Ref, "refs/heads/"):
		change.Name, ref.RefType, ref.Ref = event.EventBranch, "branch", strings.TrimPrefix(command.Ref, "refs/heads/")
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(default_branch, '') AS default_branch FROM repositories WHERE id = $1`,
			repoID).Scan(&ref.DefaultBranch); err != nil {
			return err
		}
	case strings.HasPrefix(command.Ref, "refs/tags/"):
		change.Name, ref.RefType, ref.Ref = event.EventTag, "tag", strings.TrimPrefix(command.Ref, "refs/tags/")
	default:
		return nil
	}
	return event.Enqueue(ctx, tx, change, ref)
}

func (p *PushEvents) Recover(ctx context.Context) error {
	rows, err := p.db.QueryContext(ctx, `SELECT j.repository_id AS repository_id, r.storage_id AS storage_id
		FROM webhook_push_journal AS j JOIN repositories AS r ON r.id = j.repository_id
		ORDER BY j.created_at, j.repository_id LIMIT 100`)
	if err != nil {
		return err
	}
	type target struct{ id, storageID string }
	var candidates []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.id, &t.storageID); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, t)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, candidate := range candidates {
		if err := p.recoverOne(ctx, candidate.id, candidate.storageID); err != nil {
			return fmt.Errorf("reconcile Git push journal: %w", err)
		}
	}
	return nil
}

func (p *PushEvents) recoverOne(ctx context.Context, repoID, storageID string) error {
	conn, err := p.lock(ctx, repoID, true)
	if err != nil || conn == nil {
		return err
	}
	defer unlockPush(conn, repoID)
	path, err := p.layout.RepositoryPath(storageID)
	if err != nil {
		return err
	}
	return p.reconcile(ctx, conn, repoID, path)
}
