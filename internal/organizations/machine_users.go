package organizations

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

var ErrMachineUserNotFound = errors.New("machine user not found")

// MachineUserService uses the organization membership policy for all management
// and the identity service to issue ordinary scoped automation credentials.
type MachineUserService struct {
	organizations *Service
	store         *PostgresStore
	accounts      *identity.Service
}

func NewMachineUserService(orgs *Service, store *PostgresStore, accounts *identity.Service) *MachineUserService {
	return &MachineUserService{organizations: orgs, store: store, accounts: accounts}
}

func (s *MachineUserService) Create(ctx context.Context, actor repository.Principal, orgID, login string, req audit.RequestContext) (identity.User, error) {
	if err := s.organizations.RequireOwner(ctx, actor, orgID); err != nil {
		return identity.User{}, err
	}
	login = strings.TrimSpace(login)
	if err := identity.ValidateUsername(login); err != nil {
		return identity.User{}, err
	}
	user := identity.User{ID: newID(), Username: login, Status: identity.StatusActive, MachineOrganizationID: orgID}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return identity.User{}, err
	}
	defer tx.Rollback()
	// A reserved, non-deliverable address satisfies the existing users schema.
	err = tx.QueryRowContext(ctx, `INSERT INTO users (id, username, username_folded, email, password_hash, machine_organization_id)
		VALUES ($1, $2, $3, $4, '', $5) RETURNING created_at AS created_at`,
		user.ID, login, identity.FoldName(login), user.ID+"@machine.invalid", orgID).Scan(&user.CreatedAt)
	var conflict *pgconn.PgError
	if errors.As(err, &conflict) && conflict.ConstraintName == "users_username_folded_key" {
		return identity.User{}, identity.ErrUsernameTaken
	}
	if err != nil {
		return identity.User{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO organization_members (organization_id, user_id, role)
		VALUES ($1, $2, 'member')`, orgID, user.ID); err != nil {
		return identity.User{}, err
	}
	created := s.organizations.event(actor, req, audit.ActionAccountCreated, orgID, audit.SubjectAccount)
	created.SubjectID = user.ID
	created.Detail = map[string]any{"kind": "machine_user"}
	if err := audit.Record(ctx, tx, created); err != nil {
		return identity.User{}, err
	}
	member := s.organizations.event(actor, req, audit.ActionOrganizationMemberAdded, orgID, "membership")
	member.SubjectID = user.ID
	member.Detail = map[string]any{"role": RoleMember}
	if err := recordMemberChange(ctx, tx, member, orgID, user.ID, "added", "", RoleMember); err != nil {
		return identity.User{}, err
	}
	return user, tx.Commit()
}

func (s *MachineUserService) List(ctx context.Context, actor repository.Principal, orgID string) ([]identity.User, error) {
	if err := s.organizations.RequireOwner(ctx, actor, orgID); err != nil {
		return nil, err
	}
	rows, err := s.store.db.QueryContext(ctx, `SELECT u.id AS user_id, u.username AS login, u.status AS status, u.created_at AS created_at
		FROM users AS u WHERE u.machine_organization_id = $1 ORDER BY u.username_folded`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	users := []identity.User{}
	for rows.Next() {
		user := identity.User{MachineOrganizationID: orgID}
		if err := rows.Scan(&user.ID, &user.Username, &user.Status, &user.CreatedAt); err != nil {
			return nil, err
		}
		users = append(users, user)
	}
	return users, rows.Err()
}

func (s *MachineUserService) find(ctx context.Context, actor repository.Principal, orgID, login string) (identity.User, error) {
	if err := s.organizations.RequireOwner(ctx, actor, orgID); err != nil {
		return identity.User{}, err
	}
	user, err := s.accounts.OwnerByUsername(ctx, login)
	if errors.Is(err, identity.ErrInvalidCredentials) || (err == nil && user.MachineOrganizationID != orgID) {
		return identity.User{}, ErrMachineUserNotFound
	}
	return user, err
}

func (s *MachineUserService) Revoke(ctx context.Context, actor repository.Principal, orgID, login string, req audit.RequestContext) error {
	user, err := s.find(ctx, actor, orgID, login)
	if err != nil {
		return err
	}
	return s.organizations.RemoveMember(ctx, MemberInput{Actor: actor, OrganizationID: orgID, UserID: user.ID, Request: req})
}

func (s *MachineUserService) CreateToken(ctx context.Context, actor repository.Principal, orgID, login string, in identity.CreateTokenInput, req audit.RequestContext) (identity.CreatedToken, error) {
	user, err := s.find(ctx, actor, orgID, login)
	if err != nil {
		return identity.CreatedToken{}, err
	}
	in.ActorID = user.ID
	event := s.organizations.event(actor, req, audit.ActionTokenCreated, orgID, "token")
	event.Detail = map[string]any{"machine_user_id": user.ID}
	return s.accounts.CreateManagedMachineToken(ctx, in, orgID, event)
}

func (s *MachineUserService) ListTokens(ctx context.Context, actor repository.Principal, orgID, login string) ([]identity.Token, error) {
	user, err := s.find(ctx, actor, orgID, login)
	if err != nil {
		return nil, err
	}
	return s.accounts.ListTokens(ctx, user.ID)
}

func (s *MachineUserService) RevokeToken(ctx context.Context, actor repository.Principal, orgID, login, tokenID string, req audit.RequestContext) error {
	user, err := s.find(ctx, actor, orgID, login)
	if err != nil {
		return err
	}
	if _, err := uuid.Parse(tokenID); err != nil {
		return identity.ErrInvalidToken
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, `UPDATE personal_access_tokens AS t SET revoked_at = clock_timestamp()
		WHERE t.id = $1 AND t.user_id = $2 AND t.revoked_at IS NULL RETURNING t.id AS token_id`, tokenID, user.ID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.ErrInvalidToken
	}
	if err != nil {
		return err
	}
	event := s.organizations.event(actor, req, audit.ActionTokenRevoked, orgID, "token")
	event.SubjectID = id
	event.Detail = map[string]any{"machine_user_id": user.ID}
	if err := audit.Record(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}
