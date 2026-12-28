package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// insertSQL is the one statement that writes a record.
//
// `created_at` is absent on purpose: the database sets it, so two records from
// two processes are ordered by one clock.
const insertSQL = `
	INSERT INTO audit_events (
		id, action, actor_id, actor_kind, scope_type, scope_id,
		subject_type, subject_id, detail, source_address, user_agent
	)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`

// PostgresWriter records events in PostgreSQL.
type PostgresWriter struct {
	db *sql.DB
}

// NewPostgresWriter returns a writer over an open pool.
//
// It is for a caller that has no change to make alongside the record. A domain
// write uses RecordTx instead, so both land in one transaction.
func NewPostgresWriter(db *sql.DB) *PostgresWriter {
	return &PostgresWriter{db: db}
}

// Record writes one event on its own.
func (w *PostgresWriter) Record(ctx context.Context, event Event) error {
	return Record(ctx, w.db, event)
}

// Executor is the part of a database handle the ledger needs.
//
// *sql.DB and *sql.Tx both satisfy it, which is what lets a domain store write a
// record inside its own transaction while a caller with no transaction writes one
// directly.
type Executor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Record writes one event through an executor.
//
// It is the single write path, so the identifier, the JSON encoding, and the
// null handling of an absent actor or scope are decided once.
func Record(ctx context.Context, executor Executor, event Event) error {
	_, err := RecordWithID(ctx, executor, event)
	return err
}

// RecordWithID writes an event and returns its identifier for related writes.
func RecordWithID(ctx context.Context, executor Executor, event Event) (string, error) {
	if err := event.Validate(); err != nil {
		return "", err
	}

	id, err := uuid.NewV7()
	if err != nil {
		id = uuid.New()
	}
	detail, err := encodeDetail(event.Detail)
	if err != nil {
		return "", err
	}

	_, err = executor.ExecContext(ctx, insertSQL,
		id.String(),
		event.Action,
		nullable(event.ActorID),
		string(event.ActorKind),
		string(event.ScopeType),
		nullable(event.ScopeID),
		event.SubjectType,
		nullable(event.SubjectID),
		detail,
		nullable(event.SourceAddress),
		nullable(event.UserAgent),
	)
	if err != nil {
		return "", fmt.Errorf("record the audit event %s: %w", event.Action, err)
	}
	return id.String(), nil
}

// encodeDetail renders a detail blob.
//
// A nil detail becomes `{}` rather than NULL, so a query never has to tell "no
// detail" from "a detail that was not recorded".
func encodeDetail(detail map[string]any) ([]byte, error) {
	if len(detail) == 0 {
		return []byte("{}"), nil
	}
	encoded, err := json.Marshal(detail)
	if err != nil {
		return nil, fmt.Errorf("encode the audit detail: %w", err)
	}
	return encoded, nil
}

// nullable turns an empty identifier into SQL NULL.
func nullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// Reader reads the ledger, for the tests that assert what was recorded and for
// the query surface phase 8 adds.
type Reader struct {
	db *sql.DB
}

// NewReader returns a reader over an open pool.
func NewReader(db *sql.DB) *Reader {
	return &Reader{db: db}
}

// Entry is one stored record.
type Entry struct {
	ID            string
	Action        string
	ActorID       string
	ActorName     string
	ActorKind     string
	ScopeType     string
	ScopeID       string
	SubjectType   string
	SubjectID     string
	Detail        map[string]any
	SourceAddress string
	UserAgent     string
	// CreatedAt is when the record was written, set by the database.
	//
	// It is read here because a reader asking for the history of something needs to know when
	// each change happened — W2.2's state-change history is unreadable without it — and because
	// the query already orders by this column, so exposing it costs no extra work. `Event`, the
	// write-side type, still has no timestamp: the rule that the application does not generate
	// "now" applies to writing, not to reading back what the database recorded.
	CreatedAt time.Time
}

// ForSubject returns the records about one subject, oldest first.
//
// It exists for the domain tests, which assert that an operation recorded what
// it claims to have recorded, and it is the shape the phase-8 console queries.
func (r *Reader) ForSubject(ctx context.Context, subjectType, subjectID string) ([]Entry, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT ae.id, ae.action, COALESCE(ae.actor_id::text, ''), COALESCE(actor.username, ''),
		       ae.actor_kind, ae.scope_type, COALESCE(ae.scope_id::text, ''), ae.subject_type,
		       COALESCE(ae.subject_id::text, ''), ae.detail, COALESCE(ae.source_address, ''),
		       COALESCE(ae.user_agent, ''), ae.created_at
		FROM audit_events ae
		LEFT JOIN users actor ON actor.id = ae.actor_id
		WHERE ae.subject_type = $1 AND ae.subject_id = $2
		ORDER BY ae.created_at, ae.id`, subjectType, subjectID)
	if err != nil {
		return nil, fmt.Errorf("read the audit trail: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var entries []Entry
	for rows.Next() {
		var (
			entry  Entry
			detail []byte
		)
		if err := rows.Scan(
			&entry.ID, &entry.Action, &entry.ActorID, &entry.ActorName, &entry.ActorKind, &entry.ScopeType,
			&entry.ScopeID, &entry.SubjectType, &entry.SubjectID, &detail,
			&entry.SourceAddress, &entry.UserAgent, &entry.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("read an audit record: %w", err)
		}
		if err := json.Unmarshal(detail, &entry.Detail); err != nil {
			return nil, fmt.Errorf("decode the audit detail: %w", err)
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// ForRepository returns the activity records associated with a repository.
// Issue, comment, label, and milestone records carry repository_id in their
// detail because their audit scope is the changed object. Direct repository
// records are selected by scope. The extra row reports whether another page
// exists without computing a total.
func (r *Reader) ForRepository(ctx context.Context, repositoryID string, limit, offset int) ([]Entry, bool, error) {
	return r.feed(ctx, `
		(ae.scope_type = 'repository' AND ae.scope_id = $1::uuid)
		OR ae.detail->>'repository_id' = $1::text
		OR ae.detail->>'from_repository_id' = $1::text`, repositoryID, limit, offset)
}

// ForOrganization returns activity for an organization and its repositories.
func (r *Reader) ForOrganization(ctx context.Context, organizationID string, limit, offset int) ([]Entry, bool, error) {
	return r.feed(ctx, `
		(ae.scope_type = 'organization' AND ae.scope_id = $1::uuid)
		OR ae.detail->>'organization_id' = $1::text
		OR ae.detail->>'target_organization_id' = $1::text
		OR (ae.scope_type = 'repository' AND EXISTS (
			SELECT 1 FROM repositories repo
			WHERE repo.id = ae.scope_id::uuid AND repo.organization_id = $1::uuid
		))`, organizationID, limit, offset)
}

func (r *Reader) feed(ctx context.Context, predicate, scopeID string, limit, offset int) ([]Entry, bool, error) {
	if limit < 1 {
		limit = 30
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT ae.id, ae.action, COALESCE(ae.actor_id::text, ''), COALESCE(actor.username, ''),
		       ae.actor_kind, ae.scope_type, COALESCE(ae.scope_id::text, ''), ae.subject_type,
		       COALESCE(ae.subject_id::text, ''), ae.detail, COALESCE(ae.source_address, ''),
		       COALESCE(ae.user_agent, ''), ae.created_at
		FROM audit_events ae
		LEFT JOIN users actor ON actor.id = ae.actor_id
		WHERE `+predicate+`
		ORDER BY ae.created_at DESC, ae.id DESC
		LIMIT $2 OFFSET $3`, scopeID, limit+1, offset)
	if err != nil {
		return nil, false, fmt.Errorf("read the activity feed: %w", err)
	}
	defer func() { _ = rows.Close() }()

	entries := make([]Entry, 0, limit)
	for rows.Next() {
		var entry Entry
		var detail []byte
		if err := rows.Scan(&entry.ID, &entry.Action, &entry.ActorID, &entry.ActorName,
			&entry.ActorKind, &entry.ScopeType, &entry.ScopeID, &entry.SubjectType,
			&entry.SubjectID, &detail, &entry.SourceAddress, &entry.UserAgent, &entry.CreatedAt); err != nil {
			return nil, false, fmt.Errorf("read an activity record: %w", err)
		}
		if err := json.Unmarshal(detail, &entry.Detail); err != nil {
			return nil, false, fmt.Errorf("decode the activity detail: %w", err)
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	more := len(entries) > limit
	if more {
		entries = entries[:limit]
	}
	return entries, more, nil
}

// Count returns how many records exist, which a test uses to prove that a
// refused write left no trace and that an accepted one left exactly one.
func (r *Reader) Count(ctx context.Context) (int, error) {
	var count int
	if err := r.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
		return 0, fmt.Errorf("count the audit records: %w", err)
	}
	return count, nil
}

// UpdateIsRefused reports whether the database refuses to change a record.
//
// It exists so a test can assert the guarantee rather than restate it: the
// append-only rule is a trigger, and a comment claiming a trigger exists is not
// evidence that it does.
func (r *Reader) UpdateIsRefused(ctx context.Context, action string) error {
	_, err := r.db.ExecContext(ctx, "UPDATE audit_events SET action = action WHERE action = $1", action)
	if err == nil {
		return errors.New("the database allowed an audit record to be updated")
	}
	return nil
}
