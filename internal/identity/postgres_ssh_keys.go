package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/jackc/pgx/v5/pgconn"
)

const sshKeyColumns = `id, user_id, title, key_type, fingerprint, public_key, created_at, last_used_at, revoked_at`

func scanSSHKey(row interface{ Scan(...any) error }) (SSHKey, error) {
	var key SSHKey
	err := row.Scan(&key.ID, &key.UserID, &key.Title, &key.Type, &key.Fingerprint, &key.PublicKey, &key.CreatedAt, &key.LastUsedAt, &key.RevokedAt)
	return key, err
}

func (s *PostgresStore) CreateSSHKey(ctx context.Context, key SSHKey, event audit.Event) (SSHKey, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SSHKey{}, fmt.Errorf("begin SSH key registration: %w", err)
	}
	defer tx.Rollback()
	if err := LockSSHKeyFingerprint(ctx, tx, key.Fingerprint, true); err != nil {
		return SSHKey{}, err
	}
	created, err := scanSSHKey(tx.QueryRowContext(ctx, `
		INSERT INTO ssh_keys (id, user_id, title, key_type, fingerprint, public_key)
		SELECT $1, id, $3, $4, $5, $6 FROM users WHERE id = $2 AND status = 'active'
		RETURNING `+sshKeyColumns, key.ID, key.UserID, key.Title, key.Type, key.Fingerprint, key.PublicKey))
	if errors.Is(err, sql.ErrNoRows) {
		return SSHKey{}, ErrInvalidCredentials
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "ssh_keys_fingerprint_key" {
		return SSHKey{}, ErrDuplicateSSHKey
	}
	if err != nil {
		return SSHKey{}, fmt.Errorf("register SSH key: %w", err)
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return SSHKey{}, err
	}
	if err := tx.Commit(); err != nil {
		return SSHKey{}, fmt.Errorf("commit SSH key registration: %w", err)
	}
	return created, nil
}

func (s *PostgresStore) ListSSHKeys(ctx context.Context, userID string) ([]SSHKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+sshKeyColumns+`
		FROM ssh_keys WHERE user_id = $1 ORDER BY created_at DESC, id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list SSH keys: %w", err)
	}
	defer rows.Close()
	keys := []SSHKey{}
	for rows.Next() {
		key, err := scanSSHKey(rows)
		if err != nil {
			return nil, fmt.Errorf("read SSH key: %w", err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list SSH keys: %w", err)
	}
	return keys, nil
}

func (s *PostgresStore) RevokeSSHKey(ctx context.Context, userID, keyID string, event audit.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin SSH key revocation: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		UPDATE ssh_keys k SET revoked_at = clock_timestamp()
		FROM users u WHERE k.id = $1 AND k.user_id = $2 AND k.revoked_at IS NULL
			AND u.id = k.user_id AND u.status = 'active'`, keyID, userID)
	if err != nil {
		return fmt.Errorf("revoke SSH key: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("revoke SSH key: %w", err)
	}
	if updated == 0 {
		return ErrSSHKeyNotFound
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) CheckSSHKey(ctx context.Context, fingerprint string) error {
	var match bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM ssh_keys k JOIN users u ON u.id = k.user_id
		WHERE k.fingerprint = $1 AND k.revoked_at IS NULL AND u.status = 'active')`, fingerprint).Scan(&match)
	if err != nil {
		return fmt.Errorf("check SSH key: %w", err)
	}
	if !match {
		return ErrInvalidCredentials
	}
	return nil
}

func (s *PostgresStore) UseSSHKey(ctx context.Context, fingerprint string) (User, error) {
	var user User
	err := s.db.QueryRowContext(ctx, `
		UPDATE ssh_keys k SET last_used_at = clock_timestamp()
		FROM users u WHERE k.fingerprint = $1 AND k.revoked_at IS NULL
			AND u.id = k.user_id AND u.status = 'active'
		RETURNING u.id, u.username, u.email, u.status, u.is_admin, u.created_at,
		          COALESCE(u.machine_organization_id::text, '') AS machine_organization_id`, fingerprint).
		Scan(&user.ID, &user.Username, &user.Email, &user.Status, &user.IsAdmin, &user.CreatedAt, &user.MachineOrganizationID)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrInvalidCredentials
	}
	if err != nil {
		return User{}, fmt.Errorf("resolve SSH key: %w", err)
	}
	return user, nil
}

// LockSSHKeyFingerprint serializes account and deploy-key registrations for a
// fingerprint. Each table's unique constraint handles same-kind collisions.
// A key offered for SSH must have one unambiguous credential kind.
func LockSSHKeyFingerprint(ctx context.Context, tx *sql.Tx, fingerprint string, accountKey bool) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 42014))`, fingerprint); err != nil {
		return err
	}
	other := `SELECT EXISTS (SELECT 1 FROM ssh_keys WHERE fingerprint = $1) AS duplicate`
	if accountKey {
		other = `SELECT EXISTS (SELECT 1 FROM deploy_keys WHERE fingerprint = $1) AS duplicate`
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, other, fingerprint).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return ErrDuplicateSSHKey
	}
	return nil
}
