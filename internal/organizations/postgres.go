package organizations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/go-gitnest/GitNest/internal/assignees"
	"github.com/go-gitnest/GitNest/internal/audit"
	hookevent "github.com/go-gitnest/GitNest/internal/webhooks/event"
	"github.com/google/uuid"
)

type PostgresStore struct {
	db     *sql.DB
	access interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
}

func NewPostgresStore(db *sql.DB) *PostgresStore { return &PostgresStore{db: db, access: db} }

// WithAccessTransaction binds the membership and team grant reads to tx.
func (s *PostgresStore) WithAccessTransaction(tx *sql.Tx) *PostgresStore {
	return &PostgresStore{db: s.db, access: tx}
}

const orgColumns = `id, login, display_name, avatar_url, bio, location, website, created_at, updated_at`

func scanOrganization(row interface{ Scan(...any) error }) (Organization, error) {
	var o Organization
	err := row.Scan(&o.ID, &o.Login, &o.DisplayName, &o.AvatarURL, &o.Bio, &o.Location, &o.Website, &o.CreatedAt, &o.UpdatedAt)
	return o, err
}

func (s *PostgresStore) Create(ctx context.Context, n New, event audit.Event) (Organization, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Organization{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var o Organization
	err = tx.QueryRowContext(ctx, `INSERT INTO organizations (id,login,login_folded,display_name,avatar_url,bio,location,website) VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING `+orgColumns, n.ID, n.Login, n.LoginFolded, n.DisplayName, n.AvatarURL, n.Bio, n.Location, n.Website).Scan(&o.ID, &o.Login, &o.DisplayName, &o.AvatarURL, &o.Bio, &o.Location, &o.Website, &o.CreatedAt, &o.UpdatedAt)
	if err != nil {
		if strings.Contains(err.Error(), "organizations_login_key") {
			return Organization{}, ErrLoginTaken
		}
		return Organization{}, fmt.Errorf("create organization: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO organization_members (organization_id,user_id,role) VALUES ($1,$2,'owner')`, n.ID, n.OwnerID); err != nil {
		return Organization{}, fmt.Errorf("create organization owner: %w", err)
	}
	// Every organization starts with a managed owners team. Its membership is
	// synchronized with owner membership below, so it cannot drift into a second
	// source of truth.
	if _, err = tx.ExecContext(ctx, `INSERT INTO teams (id,organization_id,name,slug,description,visibility,is_owners) VALUES ($1,$2,'Owners','owners','Organization owners','secret',TRUE)`, uuid.NewString(), n.ID); err != nil {
		return Organization{}, fmt.Errorf("create owners team: %w", err)
	}
	var ownersTeamID string
	if err = tx.QueryRowContext(ctx, `SELECT id FROM teams WHERE organization_id=$1 AND is_owners=TRUE`, n.ID).Scan(&ownersTeamID); err != nil {
		return Organization{}, fmt.Errorf("find owners team: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO team_members(team_id,user_id,role) VALUES($1,$2,'maintainer')`, ownersTeamID, n.OwnerID); err != nil {
		return Organization{}, fmt.Errorf("create owners team member: %w", err)
	}
	if err = audit.Record(ctx, tx, event); err != nil {
		return Organization{}, err
	}
	if err = tx.Commit(); err != nil {
		return Organization{}, err
	}
	return o, nil
}

func (s *PostgresStore) FindByID(ctx context.Context, id string) (Organization, error) {
	o, err := scanOrganization(s.db.QueryRowContext(ctx, "SELECT "+orgColumns+" FROM organizations WHERE id=$1", id))
	if errors.Is(err, sql.ErrNoRows) {
		return Organization{}, ErrNotFound
	}
	if err != nil {
		return Organization{}, fmt.Errorf("find organization: %w", err)
	}
	return o, nil
}
func (s *PostgresStore) FindByLogin(ctx context.Context, login string) (Organization, error) {
	o, err := scanOrganization(s.db.QueryRowContext(ctx, "SELECT "+orgColumns+" FROM organizations WHERE login_folded=$1", login))
	if errors.Is(err, sql.ErrNoRows) {
		return Organization{}, ErrNotFound
	}
	if err != nil {
		return Organization{}, fmt.Errorf("find organization: %w", err)
	}
	return o, nil
}

func (s *PostgresStore) UpdateProfile(ctx context.Context, id string, values map[string]string, event audit.Event) (Organization, error) {
	if len(values) == 0 {
		return s.FindByID(ctx, id)
	}
	allowed := map[string]bool{"display_name": true, "avatar_url": true, "bio": true, "location": true, "website": true}
	sets := make([]string, 0, len(values))
	args := []any{id}
	i := 2
	for key, value := range values {
		if !allowed[key] {
			continue
		}
		sets = append(sets, fmt.Sprintf("%s=$%d", key, i))
		args = append(args, value)
		i++
	}
	if len(sets) == 0 {
		return s.FindByID(ctx, id)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Organization{}, err
	}
	defer func() { _ = tx.Rollback() }()
	query := "UPDATE organizations SET " + strings.Join(sets, ",") + ",updated_at=NOW() WHERE id=$1 RETURNING " + orgColumns
	o, err := scanOrganization(tx.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Organization{}, ErrNotFound
	}
	if err != nil {
		return Organization{}, err
	}
	if err = audit.Record(ctx, tx, event); err != nil {
		return Organization{}, err
	}
	if err = tx.Commit(); err != nil {
		return Organization{}, err
	}
	return o, nil
}

func (s *PostgresStore) Membership(ctx context.Context, orgID, userID string) (Role, bool, error) {
	var role string
	err := s.access.QueryRowContext(ctx, "SELECT role FROM organization_members WHERE organization_id=$1 AND user_id=$2", orgID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return Role(role), true, nil
}

func (s *PostgresStore) ListMembers(ctx context.Context, orgID, search string) ([]Member, error) {
	pattern := "%" + strings.ToLower(strings.TrimSpace(search)) + "%"
	rows, err := s.db.QueryContext(ctx, `SELECT m.organization_id,m.user_id,u.username,u.email,m.role,m.created_at FROM organization_members m JOIN users u ON u.id=m.user_id WHERE m.organization_id=$1 AND ($2='' OR u.username_folded LIKE $2 OR lower(u.email) LIKE $2) ORDER BY u.username_folded`, orgID, pattern)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		var role string
		if err := rows.Scan(&m.OrganizationID, &m.UserID, &m.Username, &m.Email, &role, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.Role = Role(role)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *PostgresStore) AddMember(ctx context.Context, orgID, userID string, role Role, event audit.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "INSERT INTO organization_members(organization_id,user_id,role) VALUES($1,$2,$3)", orgID, userID, string(role))
	if err != nil {
		if strings.Contains(err.Error(), "organization_members_pkey") {
			return ErrMemberExists
		}
		return err
	}
	if role == RoleOwner {
		if _, err = tx.ExecContext(ctx, `INSERT INTO team_members(team_id,user_id,role) SELECT id,$2,'maintainer' FROM teams WHERE organization_id=$1 AND is_owners=TRUE ON CONFLICT (team_id,user_id) DO UPDATE SET role='maintainer'`, orgID, userID); err != nil {
			return err
		}
	}
	if err = recordMemberChange(ctx, tx, event, orgID, userID, "added", "", role); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) ChangeRole(ctx context.Context, orgID, userID string, role Role, event audit.Event) error {
	return s.memberMutation(ctx, orgID, userID, role, event, false)
}
func (s *PostgresStore) RemoveMember(ctx context.Context, orgID, userID string, event audit.Event) error {
	return s.memberMutation(ctx, orgID, userID, "", event, true)
}

func (s *PostgresStore) memberMutation(ctx context.Context, orgID, userID string, role Role, event audit.Event, remove bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var current string
	err = tx.QueryRowContext(ctx, "SELECT role FROM organization_members WHERE organization_id=$1 AND user_id=$2 FOR UPDATE", orgID, userID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMemberNotFound
	}
	if err != nil {
		return err
	}
	if !remove && current == string(role) {
		return tx.Commit()
	}
	if current == string(RoleOwner) && (remove || role == RoleMember) {
		var owners int
		if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM organization_members WHERE organization_id=$1 AND role='owner'", orgID).Scan(&owners); err != nil {
			return err
		}
		if owners <= 1 {
			return ErrLastOwner
		}
	}
	if remove {
		_, err = tx.ExecContext(ctx, "DELETE FROM organization_members WHERE organization_id=$1 AND user_id=$2", orgID, userID)
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE organization_members SET role=$3,updated_at=NOW() WHERE organization_id=$1 AND user_id=$2", orgID, userID, string(role))
	}
	if err != nil {
		return err
	}
	if remove || role == RoleMember {
		if _, err = tx.ExecContext(ctx, `DELETE FROM team_members WHERE team_id IN (SELECT id FROM teams WHERE organization_id=$1 AND is_owners=TRUE) AND user_id=$2`, orgID, userID); err != nil {
			return err
		}
	}
	if remove {
		if _, err = tx.ExecContext(ctx, `UPDATE users SET status = 'disabled'
			WHERE id = $1 AND machine_organization_id = $2`, userID, orgID); err != nil {
			return err
		}
		// Assignments backed by this membership end with it, in this
		// transaction, unless a direct or team grant still covers the
		// account. A role change needs no cleanup: a member still holds
		// explicit read access, so assignments remain eligible.
		if _, err = assignees.PruneTx(ctx, tx, event, assignees.Scope{
			UserID: userID, OrganizationID: orgID,
		}, "access_revoked"); err != nil {
			return err
		}
	}
	action := "edited"
	if remove {
		action = "removed"
	}
	if err = recordMemberChange(ctx, tx, event, orgID, userID, action, Role(current), role); err != nil {
		return err
	}
	return tx.Commit()
}

func recordMemberChange(ctx context.Context, tx *sql.Tx, event audit.Event, orgID, userID, action string, previous, role Role) error {
	id, err := audit.RecordWithID(ctx, tx, event)
	if err != nil {
		return err
	}
	member, err := hookevent.LoadAccount(ctx, tx, userID)
	if err != nil {
		return err
	}
	payload := hookevent.MemberPayload{Member: member, Scope: "organization", Role: string(role)}
	if previous != "" {
		payload.Changes = map[string]hookevent.Change{"role": {From: string(previous)}}
	}
	return hookevent.Enqueue(ctx, tx, hookevent.Occurrence{Name: hookevent.EventMember, Action: action,
		Key: id, OrganizationID: orgID, SenderID: event.ActorID}, payload)
}
