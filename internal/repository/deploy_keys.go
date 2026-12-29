package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/permission"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/ssh"
)

var ErrDeployKeyNotFound = errors.New("deploy key not found")

type DeployKey struct {
	ID, RepositoryID, Title, Type, Fingerprint, PublicKey string
	ReadOnly                                              bool
	CreatedAt                                             time.Time
	LastUsedAt, RevokedAt                                 *time.Time
}

// DeployKeyCredential carries a verified key's repository binding into
// Authorize. It cannot inherit the grant of the account that registered it.
type DeployKeyCredential struct {
	repositoryID string
	readOnly     bool
}

// DeployKeyPrincipal is the transport-neutral principal produced after an SSH
// key has passed the credential store's revocation check.
func DeployKeyPrincipal(repositoryID string, readOnly bool) Principal {
	return Principal{Kind: KindDeployKey, deployKey: &DeployKeyCredential{repositoryID: repositoryID, readOnly: readOnly}}
}

type DeployKeyService struct {
	store  *PostgresStore
	access *Service
}

func NewDeployKeyService(store *PostgresStore, access *Service) *DeployKeyService {
	return &DeployKeyService{store: store, access: access}
}

func (s *DeployKeyService) Register(ctx context.Context, actor Principal, repositoryID, title, publicKey string, readOnly bool, request audit.RequestContext) (DeployKey, error) {
	if _, _, err := s.access.RequireResource(ctx, actor, repositoryID, permission.Administration, LevelAdmin, LevelAdmin); err != nil {
		return DeployKey{}, err
	}
	public, err := identity.PrepareSSHKey(title, publicKey)
	if err != nil {
		return DeployKey{}, err
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return DeployKey{}, err
	}
	defer tx.Rollback()
	if err := identity.LockSSHKeyFingerprint(ctx, tx, public.Fingerprint, false); err != nil {
		return DeployKey{}, err
	}
	key, err := scanDeployKey(tx.QueryRowContext(ctx, `
		INSERT INTO deploy_keys AS k (id, repository_id, created_by, title, key_type, fingerprint, public_key, read_only)
		VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8)
		RETURNING `+deployKeyColumns, public.ID, repositoryID, actor.UserID, public.Title, public.Type,
		public.Fingerprint, public.PublicKey, readOnly))
	var conflict *pgconn.PgError
	if errors.As(err, &conflict) && conflict.ConstraintName == "deploy_keys_fingerprint_key" {
		return DeployKey{}, identity.ErrDuplicateSSHKey
	}
	if err != nil {
		return DeployKey{}, err
	}
	if err := audit.Record(ctx, tx, deployKeyEvent(actor, key, audit.ActionDeployKeyCreated, request)); err != nil {
		return DeployKey{}, err
	}
	return key, tx.Commit()
}

func (s *DeployKeyService) List(ctx context.Context, actor Principal, repositoryID string) ([]DeployKey, error) {
	if _, _, err := s.access.RequireResource(ctx, actor, repositoryID, permission.Administration, LevelAdmin, LevelAdmin); err != nil {
		return nil, err
	}
	rows, err := s.store.db.QueryContext(ctx, `SELECT `+deployKeyColumns+`
		FROM deploy_keys AS k WHERE k.repository_id = $1 ORDER BY k.created_at DESC, k.id DESC`, repositoryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []DeployKey{}
	for rows.Next() {
		key, err := scanDeployKey(rows)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func (s *DeployKeyService) Revoke(ctx context.Context, actor Principal, repositoryID, id string, request audit.RequestContext) error {
	if _, _, err := s.access.RequireResource(ctx, actor, repositoryID, permission.Administration, LevelAdmin, LevelAdmin); err != nil {
		return err
	}
	if _, err := uuid.Parse(id); err != nil {
		return ErrDeployKeyNotFound
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	key, err := scanDeployKey(tx.QueryRowContext(ctx, `
		UPDATE deploy_keys AS k SET revoked_at = clock_timestamp()
		WHERE k.repository_id = $1 AND k.id = $2 AND k.revoked_at IS NULL RETURNING `+deployKeyColumns, repositoryID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDeployKeyNotFound
	}
	if err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, deployKeyEvent(actor, key, audit.ActionDeployKeyRevoked, request)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *DeployKeyService) CheckDeployKey(ctx context.Context, public ssh.PublicKey) error {
	var valid bool
	err := s.store.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM deploy_keys WHERE fingerprint = $1 AND revoked_at IS NULL) AS valid`, ssh.FingerprintSHA256(public)).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return identity.ErrInvalidCredentials
	}
	return nil
}

// UseDeployKey runs only after the SSH signature was verified. The conditional
// write observes revocations between the key offer and signature verification.
func (s *DeployKeyService) UseDeployKey(ctx context.Context, public ssh.PublicKey) (Principal, error) {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return Anonymous(), err
	}
	defer tx.Rollback()
	key, err := scanDeployKey(tx.QueryRowContext(ctx, `
		UPDATE deploy_keys AS k SET last_used_at = clock_timestamp()
		WHERE k.fingerprint = $1 AND k.revoked_at IS NULL RETURNING `+deployKeyColumns, ssh.FingerprintSHA256(public)))
	if errors.Is(err, sql.ErrNoRows) {
		return Anonymous(), identity.ErrInvalidCredentials
	}
	if err != nil {
		return Anonymous(), err
	}
	actor := DeployKeyPrincipal(key.RepositoryID, key.ReadOnly)
	if err := audit.Record(ctx, tx, deployKeyEvent(actor, key, audit.ActionDeployKeyUsed, audit.RequestContext{})); err != nil {
		return Anonymous(), err
	}
	if err := tx.Commit(); err != nil {
		return Anonymous(), err
	}
	return actor, nil
}

const deployKeyColumns = `k.id AS key_id, k.repository_id AS repository_id, k.title AS title,
	k.key_type AS key_type, k.fingerprint AS fingerprint, k.public_key AS public_key, k.read_only AS read_only,
	k.created_at AS created_at, k.last_used_at AS last_used_at, k.revoked_at AS revoked_at`

func scanDeployKey(row interface{ Scan(...any) error }) (DeployKey, error) {
	var key DeployKey
	err := row.Scan(&key.ID, &key.RepositoryID, &key.Title, &key.Type, &key.Fingerprint, &key.PublicKey,
		&key.ReadOnly, &key.CreatedAt, &key.LastUsedAt, &key.RevokedAt)
	return key, err
}

func deployKeyEvent(actor Principal, key DeployKey, action string, request audit.RequestContext) audit.Event {
	id, kind, address, agent := actor.AuditActor(request)
	return audit.Event{Action: action, ActorID: id, ActorKind: kind, ScopeType: audit.ScopeRepository,
		ScopeID: key.RepositoryID, SubjectType: "deploy_key", SubjectID: key.ID, SourceAddress: address, UserAgent: agent,
		Detail: map[string]any{"read_only": key.ReadOnly}}
}
