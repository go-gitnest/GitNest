package organizations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/go-gitnest/GitNest/internal/assignees"
	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

const teamColumns = `id, organization_id, name, slug, description, visibility,
	COALESCE(parent_team_id::text, ''), is_owners, created_at, updated_at`

func scanTeam(row interface{ Scan(...any) error }) (Team, error) {
	var team Team
	var visibility string
	if err := row.Scan(&team.ID, &team.OrganizationID, &team.Name, &team.Slug, &team.Description, &visibility,
		&team.ParentTeamID, &team.IsOwners, &team.CreatedAt, &team.UpdatedAt); err != nil {
		return Team{}, err
	}
	team.Visibility = TeamVisibility(visibility)
	return team, nil
}

func (s *PostgresStore) CreateTeam(ctx context.Context, n NewTeam, event audit.Event) (Team, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Team{}, err
	}
	defer func() { _ = tx.Rollback() }()
	team, err := scanTeam(tx.QueryRowContext(ctx, `
		INSERT INTO teams(id,organization_id,name,slug,description,visibility,parent_team_id)
		VALUES($1,$2,$3,$4,$5,$6,NULLIF($7,'')::uuid)
		RETURNING `+teamColumns, n.ID, n.OrganizationID, n.Name, n.Slug, n.Description, string(n.Visibility), n.ParentTeamID))
	if err != nil {
		if strings.Contains(err.Error(), "teams_organization_id_slug_key") {
			return Team{}, ErrTeamNameTaken
		}
		return Team{}, err
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return Team{}, err
	}
	if err := tx.Commit(); err != nil {
		return Team{}, err
	}
	return team, nil
}

func (s *PostgresStore) FindTeamByID(ctx context.Context, id string) (Team, error) {
	team, err := scanTeam(s.db.QueryRowContext(ctx, "SELECT "+teamColumns+" FROM teams WHERE id=$1", id))
	if errors.Is(err, sql.ErrNoRows) {
		return Team{}, ErrTeamNotFound
	}
	return team, err
}

func (s *PostgresStore) FindTeamBySlug(ctx context.Context, organizationID, slug string) (Team, error) {
	team, err := scanTeam(s.db.QueryRowContext(ctx, "SELECT "+teamColumns+" FROM teams WHERE organization_id=$1 AND slug=$2", organizationID, slug))
	if errors.Is(err, sql.ErrNoRows) {
		return Team{}, ErrTeamNotFound
	}
	return team, err
}

func (s *PostgresStore) ListTeams(ctx context.Context, organizationID string) ([]Team, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+teamColumns+" FROM teams WHERE organization_id=$1 ORDER BY is_owners DESC, slug", organizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var teams []Team
	for rows.Next() {
		team, scanErr := scanTeam(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		teams = append(teams, team)
	}
	return teams, rows.Err()
}

func (s *PostgresStore) UpdateTeam(ctx context.Context, id string, values map[string]string, event audit.Event) (Team, error) {
	allowed := map[string]bool{"name": true, "slug": true, "description": true, "visibility": true}
	sets := make([]string, 0, len(values))
	args := []any{id}
	position := 2
	for key, value := range values {
		if allowed[key] {
			sets = append(sets, fmt.Sprintf("%s=$%d", key, position))
			args = append(args, value)
			position++
		}
	}
	if len(sets) == 0 {
		return s.FindTeamByID(ctx, id)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Team{}, err
	}
	defer func() { _ = tx.Rollback() }()
	team, err := scanTeam(tx.QueryRowContext(ctx, "UPDATE teams SET "+strings.Join(sets, ",")+",updated_at=NOW() WHERE id=$1 AND is_owners=FALSE RETURNING "+teamColumns, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Team{}, ErrOwnersTeamProtected
	}
	if err != nil {
		if strings.Contains(err.Error(), "teams_organization_id_slug_key") {
			return Team{}, ErrTeamNameTaken
		}
		return Team{}, err
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return Team{}, err
	}
	if err := tx.Commit(); err != nil {
		return Team{}, err
	}
	return team, nil
}

func (s *PostgresStore) DeleteTeam(ctx context.Context, id string, event audit.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var owners bool
	var organizationID string
	err = tx.QueryRowContext(ctx, "SELECT is_owners, organization_id FROM teams WHERE id=$1 FOR UPDATE", id).Scan(&owners, &organizationID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTeamNotFound
	}
	if err != nil {
		return err
	}
	if owners {
		return ErrOwnersTeamProtected
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM teams WHERE id=$1", id); err != nil {
		return err
	}
	// The team's grants and memberships cascaded away and its children were
	// detached, so assignments backed by any of those end here unless
	// another explicit grant still covers the account.
	if _, err = assignees.PruneTx(ctx, tx, event, assignees.Scope{
		OrganizationID: organizationID,
	}, "access_revoked"); err != nil {
		return err
	}
	if err = audit.Record(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) AddTeamMember(ctx context.Context, teamID, userID string, role TeamRole, event audit.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "INSERT INTO team_members(team_id,user_id,role) VALUES($1,$2,$3)", teamID, userID, string(role))
	if err != nil {
		if strings.Contains(err.Error(), "team_members_pkey") {
			return ErrTeamMemberExists
		}
		return err
	}
	if err = audit.Record(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) ListTeamMembers(ctx context.Context, teamID string) ([]TeamMember, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tm.team_id,tm.user_id,u.username,u.email,tm.role,tm.created_at FROM team_members tm JOIN users u ON u.id=tm.user_id WHERE tm.team_id=$1 ORDER BY u.username_folded`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []TeamMember
	for rows.Next() {
		var member TeamMember
		var role string
		if err := rows.Scan(&member.TeamID, &member.UserID, &member.Username, &member.Email, &role, &member.CreatedAt); err != nil {
			return nil, err
		}
		member.Role = TeamRole(role)
		members = append(members, member)
	}
	return members, rows.Err()
}

func (s *PostgresStore) TeamMembership(ctx context.Context, teamID, userID string) (TeamRole, bool, error) {
	var role string
	err := s.db.QueryRowContext(ctx, "SELECT role FROM team_members WHERE team_id=$1 AND user_id=$2", teamID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return TeamRole(role), err == nil, err
}

func (s *PostgresStore) ChangeTeamMemberRole(ctx context.Context, teamID, userID string, role TeamRole, event audit.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, "UPDATE team_members SET role=$3,updated_at=NOW() WHERE team_id=$1 AND user_id=$2", teamID, userID, string(role))
	if err != nil {
		return err
	}
	count, _ := result.RowsAffected()
	if count == 0 {
		return ErrTeamMemberNotFound
	}
	if err = audit.Record(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) RemoveTeamMember(ctx context.Context, teamID, userID string, event audit.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var organizationID string
	err = tx.QueryRowContext(ctx, "SELECT organization_id FROM teams WHERE id=$1", teamID).Scan(&organizationID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTeamMemberNotFound
	}
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM team_members WHERE team_id=$1 AND user_id=$2", teamID, userID)
	if err != nil {
		return err
	}
	count, _ := result.RowsAffected()
	if count == 0 {
		return ErrTeamMemberNotFound
	}
	// Assignments backed by this team membership end with it, unless
	// organization membership, another team, or a direct grant still
	// covers the account.
	if _, err = assignees.PruneTx(ctx, tx, event, assignees.Scope{
		UserID: userID, OrganizationID: organizationID,
	}, "access_revoked"); err != nil {
		return err
	}
	if err = audit.Record(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) SetTeamParent(ctx context.Context, teamID, parentID string, event audit.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var organizationID string
	var owners bool
	err = tx.QueryRowContext(ctx, "SELECT organization_id,is_owners FROM teams WHERE id=$1 FOR UPDATE", teamID).Scan(&organizationID, &owners)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTeamNotFound
	}
	if err != nil {
		return err
	}
	if owners {
		return ErrOwnersTeamProtected
	}
	if parentID != "" {
		var parentExists, cycle bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM teams WHERE id=$1 AND organization_id=$2), EXISTS(
			WITH RECURSIVE ancestors(id,parent_team_id,path) AS (
				SELECT id,parent_team_id,ARRAY[id] FROM teams WHERE id=$1 AND organization_id=$2
				UNION ALL
				SELECT parent.id,parent.parent_team_id,child.path || parent.id FROM teams parent JOIN ancestors child ON child.parent_team_id=parent.id
				WHERE NOT parent.id=ANY(child.path)
			)
			SELECT 1 FROM ancestors WHERE id=$3)`, parentID, organizationID, teamID).Scan(&parentExists, &cycle)
		if err != nil {
			return err
		}
		if !parentExists {
			return ErrTeamNotFound
		}
		if cycle {
			return ErrTeamCycle
		}
	}
	result, err := tx.ExecContext(ctx, "UPDATE teams SET parent_team_id=NULLIF($2,'')::uuid,updated_at=NOW() WHERE id=$1", teamID, parentID)
	if err != nil {
		return err
	}
	count, _ := result.RowsAffected()
	if count == 0 {
		return ErrTeamNotFound
	}
	// Reparenting can drop grants the team inherited from its old parent
	// chain, so assignments backed by those end here.
	if _, err = assignees.PruneTx(ctx, tx, event, assignees.Scope{
		OrganizationID: organizationID,
	}, "access_revoked"); err != nil {
		return err
	}
	if err = audit.Record(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) GrantTeamRepository(ctx context.Context, teamID, repositoryID string, role repository.Level, event audit.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `
		INSERT INTO team_repository_grants(team_id,repository_id,role)
		SELECT $1,$2,$3 WHERE EXISTS (
			SELECT 1 FROM teams t JOIN repositories r ON r.organization_id=t.organization_id
			WHERE t.id=$1 AND r.id=$2)
		ON CONFLICT(team_id,repository_id) DO UPDATE SET role=EXCLUDED.role,updated_at=NOW()`, teamID, repositoryID, teamRoleText(role))
	if err != nil {
		return err
	}
	count, _ := result.RowsAffected()
	if count == 0 {
		return ErrRepositoryNotFound
	}
	if err = audit.Record(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) RevokeTeamRepository(ctx context.Context, teamID, repositoryID string, event audit.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, "DELETE FROM team_repository_grants WHERE team_id=$1 AND repository_id=$2", teamID, repositoryID)
	if err != nil {
		return err
	}
	count, _ := result.RowsAffected()
	if count == 0 {
		return ErrRepositoryNotFound
	}
	// Assignments backed by this grant end with it, including on forks
	// below the repository, unless another explicit grant covers them.
	if _, err = assignees.PruneTx(ctx, tx, event, assignees.Scope{
		RepositoryID: repositoryID,
	}, "access_revoked"); err != nil {
		return err
	}
	if err = audit.Record(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) ListTeamRepositories(ctx context.Context, teamID string) ([]TeamRepositoryGrant, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT team_id,repository_id,role FROM team_repository_grants WHERE team_id=$1 ORDER BY repository_id", teamID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	grants := []TeamRepositoryGrant{}
	for rows.Next() {
		var grant TeamRepositoryGrant
		var role string
		if err := rows.Scan(&grant.TeamID, &grant.RepositoryID, &role); err != nil {
			return nil, err
		}
		if grant.Role, err = parseTeamRole(role); err != nil {
			return nil, err
		}
		grants = append(grants, grant)
	}
	return grants, rows.Err()
}

func (s *PostgresStore) EffectiveTeamLevel(ctx context.Context, organizationID, userID, repositoryID string) (repository.Level, bool, error) {
	var role sql.NullString
	err := s.access.QueryRowContext(ctx, `
		WITH RECURSIVE team_chain(id,parent_team_id,path) AS (
			SELECT t.id,t.parent_team_id,ARRAY[t.id] FROM teams t JOIN team_members tm ON tm.team_id=t.id
			WHERE t.organization_id=$1 AND tm.user_id=$2
			UNION ALL
			SELECT parent.id,parent.parent_team_id,child.path || parent.id FROM teams parent JOIN team_chain child ON child.parent_team_id=parent.id
			WHERE NOT parent.id=ANY(child.path)
		)
		SELECT g.role FROM team_repository_grants g JOIN team_chain c ON c.id=g.team_id
		WHERE g.repository_id=$3 ORDER BY CASE g.role WHEN 'admin' THEN 3 WHEN 'write' THEN 2 ELSE 1 END DESC LIMIT 1`, organizationID, userID, repositoryID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return repository.LevelNone, false, nil
	}
	if err != nil {
		return repository.LevelNone, false, err
	}
	level, err := parseTeamRole(role.String)
	return level, err == nil, err
}

func (s *PostgresStore) CreateOutsideInvitation(ctx context.Context, n NewOutsideInvitation, event audit.Event) (OutsideInvitation, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return OutsideInvitation{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var invitation OutsideInvitation
	var role string
	err = tx.QueryRowContext(ctx, `
		INSERT INTO outside_collaborator_invitations(id,organization_id,repository_id,user_id,role,token_hash,expires_at)
		SELECT $1,$2,$3,$4,$5,$6,$7 WHERE EXISTS (
			SELECT 1 FROM repositories WHERE id=$3 AND organization_id=$2)
		RETURNING id,organization_id,repository_id,user_id,role,created_at,expires_at`, n.ID, n.OrganizationID, n.RepositoryID, n.UserID, teamRoleText(n.Role), n.TokenHash, n.ExpiresAt).Scan(&invitation.ID, &invitation.OrganizationID, &invitation.RepositoryID, &invitation.UserID, &role, &invitation.CreatedAt, &invitation.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return OutsideInvitation{}, ErrRepositoryNotFound
	}
	if err != nil {
		return OutsideInvitation{}, err
	}
	invitation.Role, err = parseTeamRole(role)
	if err != nil {
		return OutsideInvitation{}, err
	}
	// The invitation itself is consequential, so the record is committed with it.
	if err = audit.Record(ctx, tx, event); err != nil {
		return OutsideInvitation{}, err
	}
	if err = tx.Commit(); err != nil {
		return OutsideInvitation{}, err
	}
	return invitation, nil
}

func (s *PostgresStore) FindOutsideInvitationByToken(ctx context.Context, digest []byte) (OutsideInvitation, error) {
	var invitation OutsideInvitation
	var role string
	err := s.db.QueryRowContext(ctx, `SELECT id,organization_id,repository_id,user_id,role,created_at,expires_at FROM outside_collaborator_invitations WHERE token_hash=$1 AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at>NOW()`, digest).Scan(&invitation.ID, &invitation.OrganizationID, &invitation.RepositoryID, &invitation.UserID, &role, &invitation.CreatedAt, &invitation.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return OutsideInvitation{}, ErrOutsideInvitation
	}
	invitation.Role, err = parseTeamRole(role)
	return invitation, err
}

func (s *PostgresStore) AcceptOutsideInvitation(ctx context.Context, invitationID, userID string, event audit.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var organizationID, repositoryID, invitedUser, role string
	err = tx.QueryRowContext(ctx, `SELECT organization_id,repository_id,user_id,role FROM outside_collaborator_invitations WHERE id=$1 AND user_id=$2 AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at>NOW() FOR UPDATE`, invitationID, userID).Scan(&organizationID, &repositoryID, &invitedUser, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrOutsideInvitation
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO outside_collaborators(organization_id,user_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, organizationID, invitedUser); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO repository_collaborators(repository_id,user_id,role) VALUES($1,$2,$3) ON CONFLICT(repository_id,user_id) DO UPDATE SET role=EXCLUDED.role,updated_at=NOW()`, repositoryID, invitedUser, role); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE outside_collaborator_invitations SET accepted_at=NOW() WHERE id=$1", invitationID); err != nil {
		return err
	}
	if err = audit.Record(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func teamRoleText(role repository.Level) string {
	switch role {
	case repository.LevelRead:
		return "read"
	case repository.LevelWrite:
		return "write"
	case repository.LevelAdmin:
		return "admin"
	default:
		return "none"
	}
}

func parseTeamRole(role string) (repository.Level, error) {
	switch role {
	case "read":
		return repository.LevelRead, nil
	case "write":
		return repository.LevelWrite, nil
	case "admin":
		return repository.LevelAdmin, nil
	default:
		return repository.LevelNone, fmt.Errorf("stored team grant role %q is not recognised", role)
	}
}
