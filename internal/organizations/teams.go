package organizations

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

// TeamVisibility controls who in an organization can discover a team.
type TeamVisibility string

const (
	TeamVisibilitySecret TeamVisibility = "secret"
	TeamVisibilityClosed TeamVisibility = "closed"
)

// TeamRole is the relationship of an account to a team.
type TeamRole string

const (
	TeamRoleMember     TeamRole = "member"
	TeamRoleMaintainer TeamRole = "maintainer"
)

type Team struct {
	ID             string
	OrganizationID string
	Name           string
	Slug           string
	Description    string
	Visibility     TeamVisibility
	ParentTeamID   string
	IsOwners       bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type TeamMember struct {
	TeamID    string
	UserID    string
	Username  string
	Email     string
	Role      TeamRole
	CreatedAt time.Time
}

type TeamRepositoryGrant struct {
	TeamID       string
	RepositoryID string
	Role         repository.Level
}

type TeamCreateInput struct {
	Actor          repository.Principal
	OrganizationID string
	Name           string
	Description    string
	Visibility     TeamVisibility
	ParentTeamID   string
	Request        audit.RequestContext
}

type TeamUpdateInput struct {
	Actor       repository.Principal
	TeamID      string
	Name        *string
	Description *string
	Visibility  *TeamVisibility
	Request     audit.RequestContext
}

type TeamMemberInput struct {
	Actor   repository.Principal
	TeamID  string
	UserID  string
	Role    TeamRole
	Request audit.RequestContext
}

type TeamParentInput struct {
	Actor        repository.Principal
	TeamID       string
	ParentTeamID string
	Request      audit.RequestContext
}

type TeamRepositoryInput struct {
	Actor        repository.Principal
	TeamID       string
	RepositoryID string
	Role         repository.Level
	Request      audit.RequestContext
}

type OutsideInvitation struct {
	ID             string
	OrganizationID string
	RepositoryID   string
	UserID         string
	Role           repository.Level
	CreatedAt      time.Time
	ExpiresAt      time.Time
}

type OutsideInvitationInput struct {
	Actor          repository.Principal
	OrganizationID string
	RepositoryID   string
	UserID         string
	Role           repository.Level
	Request        audit.RequestContext
}

type AcceptOutsideInvitationInput struct {
	Actor          repository.Principal
	OrganizationID string
	Token          string
	Request        audit.RequestContext
}

type NewTeam struct {
	ID             string
	OrganizationID string
	Name           string
	Slug           string
	Description    string
	Visibility     TeamVisibility
	ParentTeamID   string
}

type NewOutsideInvitation struct {
	ID             string
	OrganizationID string
	RepositoryID   string
	UserID         string
	Role           repository.Level
	TokenHash      []byte
	ExpiresAt      time.Time
}

// TeamStore is the persistence contract for teams. It is separate from Store
// so existing organization-only fakes and adapters continue to compile while
// the migration is rolled out.
type TeamStore interface {
	CreateTeam(context.Context, NewTeam, audit.Event) (Team, error)
	FindTeamByID(context.Context, string) (Team, error)
	FindTeamBySlug(context.Context, string, string) (Team, error)
	ListTeams(context.Context, string) ([]Team, error)
	UpdateTeam(context.Context, string, map[string]string, audit.Event) (Team, error)
	DeleteTeam(context.Context, string, audit.Event) error
	AddTeamMember(context.Context, string, string, TeamRole, audit.Event) error
	ListTeamMembers(context.Context, string) ([]TeamMember, error)
	ChangeTeamMemberRole(context.Context, string, string, TeamRole, audit.Event) error
	RemoveTeamMember(context.Context, string, string, audit.Event) error
	TeamMembership(context.Context, string, string) (TeamRole, bool, error)
	SetTeamParent(context.Context, string, string, audit.Event) error
	GrantTeamRepository(context.Context, string, string, repository.Level, audit.Event) error
	RevokeTeamRepository(context.Context, string, string, audit.Event) error
	ListTeamRepositories(context.Context, string) ([]TeamRepositoryGrant, error)
	EffectiveTeamLevel(context.Context, string, string, string) (repository.Level, bool, error)
	CreateOutsideInvitation(context.Context, NewOutsideInvitation, audit.Event) (OutsideInvitation, error)
	FindOutsideInvitationByToken(context.Context, []byte) (OutsideInvitation, error)
	AcceptOutsideInvitation(context.Context, string, string, audit.Event) error
}

var (
	ErrTeamsUnavailable           = errors.New("team storage is not available")
	ErrTeamNotFound               = errors.New("team not found")
	ErrTeamNameTaken              = errors.New("a team with that slug already exists")
	ErrInvalidTeamVisibility      = errors.New("team visibility must be secret or closed")
	ErrInvalidTeamRole            = errors.New("team role must be member or maintainer")
	ErrTeamMemberExists           = errors.New("team member already exists")
	ErrTeamMemberNotFound         = errors.New("team member not found")
	ErrTeamCycle                  = errors.New("a team cannot be its own ancestor")
	ErrOwnersTeamProtected        = errors.New("the owners team is managed by the organization")
	ErrOrganizationMemberRequired = errors.New("team members must belong to the organization")
	ErrRepositoryNotFound         = errors.New("repository not found")
	ErrInvalidTeamGrant           = errors.New("a team grant must carry read, write, or admin")
	ErrOutsideInvitation          = errors.New("outside collaborator invitation is not valid")
	ErrOutsideCollaborator        = errors.New("the account is already an organization member")
)

func teamStore(s *Service) (TeamStore, error) {
	store, ok := s.store.(TeamStore)
	if !ok {
		return nil, ErrTeamsUnavailable
	}
	return store, nil
}

func teamID() string {
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}

// TeamSlug derives the stable route identifier from a display name. Spaces and
// punctuation become one hyphen, and the display name remains unchanged.
func TeamSlug(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func validateTeamName(name string) error {
	if name == "" {
		return errors.New("team name must not be empty")
	}
	if len(name) > 100 {
		return errors.New("team name must be at most 100 characters")
	}
	if TeamSlug(name) == "" {
		return errors.New("team name must contain a letter or digit")
	}
	return nil
}

func validateTeamVisibility(visibility TeamVisibility) error {
	if visibility != TeamVisibilitySecret && visibility != TeamVisibilityClosed {
		return ErrInvalidTeamVisibility
	}
	return nil
}

func validateTeamRole(role TeamRole) error {
	if role != TeamRoleMember && role != TeamRoleMaintainer {
		return ErrInvalidTeamRole
	}
	return nil
}

func validateTeamGrant(role repository.Level) error {
	if role < repository.LevelRead || role > repository.LevelAdmin {
		return ErrInvalidTeamGrant
	}
	return nil
}

func (s *Service) CreateTeam(ctx context.Context, in TeamCreateInput) (Team, error) {
	if err := s.require(ctx, in.Actor, in.OrganizationID, RoleOwner); err != nil {
		return Team{}, err
	}
	store, err := teamStore(s)
	if err != nil {
		return Team{}, err
	}
	name := strings.TrimSpace(in.Name)
	if err := validateTeamName(name); err != nil {
		return Team{}, err
	}
	visibility := in.Visibility
	if visibility == "" {
		visibility = TeamVisibilitySecret
	}
	if err := validateTeamVisibility(visibility); err != nil {
		return Team{}, err
	}
	if in.ParentTeamID != "" {
		parent, findErr := store.FindTeamByID(ctx, in.ParentTeamID)
		if findErr != nil || parent.OrganizationID != in.OrganizationID {
			return Team{}, ErrTeamNotFound
		}
	}
	id := teamID()
	e := s.teamEvent(in.Actor, in.Request, audit.ActionTeamCreated, in.OrganizationID, id)
	e.Detail = map[string]any{"name": name, "slug": TeamSlug(name)}
	return store.CreateTeam(ctx, NewTeam{ID: id, OrganizationID: in.OrganizationID, Name: name, Slug: TeamSlug(name), Description: strings.TrimSpace(in.Description), Visibility: visibility, ParentTeamID: in.ParentTeamID}, e)
}

func (s *Service) GetTeam(ctx context.Context, actor repository.Principal, organizationID, slug string) (Team, error) {
	store, err := teamStore(s)
	if err != nil {
		return Team{}, err
	}
	team, err := store.FindTeamBySlug(ctx, organizationID, identity.FoldName(strings.TrimSpace(slug)))
	if err != nil {
		return Team{}, ErrTeamNotFound
	}
	if err := s.canViewTeam(ctx, actor, team); err != nil {
		return Team{}, err
	}
	return team, nil
}

func (s *Service) ListTeams(ctx context.Context, actor repository.Principal, organizationID string) ([]Team, error) {
	if err := s.require(ctx, actor, organizationID, RoleMember); err != nil {
		return nil, err
	}
	store, err := teamStore(s)
	if err != nil {
		return nil, err
	}
	teams, err := store.ListTeams(ctx, organizationID)
	if err != nil {
		return nil, err
	}
	// Secret teams are only listed to their members or owners. Filtering here is
	// an authorization decision in the service, before any transport serializes it.
	out := make([]Team, 0, len(teams))
	for _, team := range teams {
		if s.canViewTeam(ctx, actor, team) == nil {
			out = append(out, team)
		}
	}
	return out, nil
}

func (s *Service) canViewTeam(ctx context.Context, actor repository.Principal, team Team) error {
	role, found, err := s.store.Membership(ctx, team.OrganizationID, actor.UserID)
	if err != nil {
		return err
	}
	if !found {
		return ErrTeamNotFound
	}
	if role == RoleOwner || team.Visibility == TeamVisibilityClosed {
		return nil
	}
	store, err := teamStore(s)
	if err != nil {
		return err
	}
	if _, member, memberErr := store.TeamMembership(ctx, team.ID, actor.UserID); memberErr != nil {
		return memberErr
	} else if member {
		return nil
	}
	return ErrTeamNotFound
}

func (s *Service) UpdateTeam(ctx context.Context, in TeamUpdateInput) (Team, error) {
	store, err := teamStore(s)
	if err != nil {
		return Team{}, err
	}
	team, err := store.FindTeamByID(ctx, in.TeamID)
	if err != nil {
		return Team{}, ErrTeamNotFound
	}
	if err = s.requireTeamManager(ctx, in.Actor, team); err != nil {
		return Team{}, err
	}
	if team.IsOwners && in.Name != nil {
		return Team{}, ErrOwnersTeamProtected
	}
	values := map[string]string{}
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if err := validateTeamName(name); err != nil {
			return Team{}, err
		}
		values["name"] = name
		values["slug"] = TeamSlug(name)
	}
	if in.Description != nil {
		if len(*in.Description) > 65536 {
			return Team{}, errors.New("team description must be at most 65536 characters")
		}
		values["description"] = *in.Description
	}
	if in.Visibility != nil {
		if err := validateTeamVisibility(*in.Visibility); err != nil {
			return Team{}, err
		}
		values["visibility"] = string(*in.Visibility)
	}
	e := s.teamEvent(in.Actor, in.Request, audit.ActionTeamUpdated, team.OrganizationID, team.ID)
	return store.UpdateTeam(ctx, team.ID, values, e)
}

func (s *Service) DeleteTeam(ctx context.Context, actor repository.Principal, teamID string, request audit.RequestContext) error {
	store, err := teamStore(s)
	if err != nil {
		return err
	}
	team, err := store.FindTeamByID(ctx, teamID)
	if err != nil {
		return ErrTeamNotFound
	}
	if err := s.require(ctx, actor, team.OrganizationID, RoleOwner); err != nil {
		return err
	}
	if team.IsOwners {
		return ErrOwnersTeamProtected
	}
	// Deleting a team cascades its members and repository grants. Child teams
	// become top-level teams, so a deletion never silently grants a child access.
	e := s.teamEvent(actor, request, audit.ActionTeamDeleted, team.OrganizationID, team.ID)
	e.Detail = map[string]any{"repository_grants": "revoked", "child_teams": "made_top_level"}
	return store.DeleteTeam(ctx, team.ID, e)
}

func (s *Service) AddTeamMember(ctx context.Context, in TeamMemberInput) error {
	store, err := teamStore(s)
	if err != nil {
		return err
	}
	team, err := store.FindTeamByID(ctx, in.TeamID)
	if err != nil {
		return ErrTeamNotFound
	}
	if err := s.requireTeamManager(ctx, in.Actor, team); err != nil {
		return err
	}
	if team.IsOwners {
		return ErrOwnersTeamProtected
	}
	if err := validateTeamRole(in.Role); err != nil {
		return err
	}
	if _, found, err := s.store.Membership(ctx, team.OrganizationID, in.UserID); err != nil {
		return err
	} else if !found {
		return ErrOrganizationMemberRequired
	}
	e := s.teamEvent(in.Actor, in.Request, audit.ActionTeamMemberAdded, team.OrganizationID, team.ID)
	e.SubjectID = in.UserID
	e.Detail = map[string]any{"role": in.Role}
	return store.AddTeamMember(ctx, team.ID, in.UserID, in.Role, e)
}

func (s *Service) ListTeamMembers(ctx context.Context, actor repository.Principal, teamID string) ([]TeamMember, error) {
	store, err := teamStore(s)
	if err != nil {
		return nil, err
	}
	team, err := store.FindTeamByID(ctx, teamID)
	if err != nil {
		return nil, ErrTeamNotFound
	}
	if err := s.canViewTeam(ctx, actor, team); err != nil {
		return nil, err
	}
	return store.ListTeamMembers(ctx, teamID)
}

func (s *Service) ChangeTeamMemberRole(ctx context.Context, in TeamMemberInput) error {
	store, err := teamStore(s)
	if err != nil {
		return err
	}
	team, err := store.FindTeamByID(ctx, in.TeamID)
	if err != nil {
		return ErrTeamNotFound
	}
	if err := s.requireTeamManager(ctx, in.Actor, team); err != nil {
		return err
	}
	if team.IsOwners {
		return ErrOwnersTeamProtected
	}
	if err := validateTeamRole(in.Role); err != nil {
		return err
	}
	current, found, err := store.TeamMembership(ctx, team.ID, in.UserID)
	if err != nil {
		return err
	}
	if !found {
		return ErrTeamMemberNotFound
	}
	if current == in.Role {
		return nil
	}
	e := s.teamEvent(in.Actor, in.Request, audit.ActionTeamMemberRoleChanged, team.OrganizationID, team.ID)
	e.SubjectID = in.UserID
	e.Detail = map[string]any{"role": audit.Change{From: current, To: in.Role}}
	return store.ChangeTeamMemberRole(ctx, team.ID, in.UserID, in.Role, e)
}

func (s *Service) RemoveTeamMember(ctx context.Context, in TeamMemberInput) error {
	store, err := teamStore(s)
	if err != nil {
		return err
	}
	team, err := store.FindTeamByID(ctx, in.TeamID)
	if err != nil {
		return ErrTeamNotFound
	}
	if err := s.requireTeamManager(ctx, in.Actor, team); err != nil {
		return err
	}
	if team.IsOwners {
		return ErrOwnersTeamProtected
	}
	e := s.teamEvent(in.Actor, in.Request, audit.ActionTeamMemberRemoved, team.OrganizationID, team.ID)
	e.SubjectID = in.UserID
	return store.RemoveTeamMember(ctx, team.ID, in.UserID, e)
}

func (s *Service) SetTeamParent(ctx context.Context, in TeamParentInput) error {
	store, err := teamStore(s)
	if err != nil {
		return err
	}
	team, err := store.FindTeamByID(ctx, in.TeamID)
	if err != nil {
		return ErrTeamNotFound
	}
	if err := s.require(ctx, in.Actor, team.OrganizationID, RoleOwner); err != nil {
		return err
	}
	if team.IsOwners {
		return ErrOwnersTeamProtected
	}
	if in.ParentTeamID == team.ID {
		return ErrTeamCycle
	}
	seen := map[string]bool{team.ID: true}
	for current := in.ParentTeamID; current != ""; {
		if seen[current] {
			return ErrTeamCycle
		}
		seen[current] = true
		parent, findErr := store.FindTeamByID(ctx, current)
		if findErr != nil || parent.OrganizationID != team.OrganizationID {
			return ErrTeamNotFound
		}
		current = parent.ParentTeamID
	}
	e := s.teamEvent(in.Actor, in.Request, audit.ActionTeamParentChanged, team.OrganizationID, team.ID)
	e.Detail = map[string]any{"parent_team_id": audit.Change{From: team.ParentTeamID, To: in.ParentTeamID}}
	return store.SetTeamParent(ctx, team.ID, in.ParentTeamID, e)
}

func (s *Service) GrantTeamRepository(ctx context.Context, in TeamRepositoryInput) error {
	store, err := teamStore(s)
	if err != nil {
		return err
	}
	team, err := store.FindTeamByID(ctx, in.TeamID)
	if err != nil {
		return ErrTeamNotFound
	}
	if err := s.require(ctx, in.Actor, team.OrganizationID, RoleOwner); err != nil {
		return err
	}
	if err := validateTeamGrant(in.Role); err != nil {
		return err
	}
	e := s.teamEvent(in.Actor, in.Request, audit.ActionTeamRepositoryGranted, team.OrganizationID, team.ID)
	e.SubjectID = in.RepositoryID
	e.Detail = map[string]any{"role": in.Role.String()}
	return store.GrantTeamRepository(ctx, team.ID, in.RepositoryID, in.Role, e)
}

func (s *Service) RevokeTeamRepository(ctx context.Context, in TeamRepositoryInput) error {
	store, err := teamStore(s)
	if err != nil {
		return err
	}
	team, err := store.FindTeamByID(ctx, in.TeamID)
	if err != nil {
		return ErrTeamNotFound
	}
	if err := s.require(ctx, in.Actor, team.OrganizationID, RoleOwner); err != nil {
		return err
	}
	e := s.teamEvent(in.Actor, in.Request, audit.ActionTeamRepositoryRevoked, team.OrganizationID, team.ID)
	e.SubjectID = in.RepositoryID
	return store.RevokeTeamRepository(ctx, team.ID, in.RepositoryID, e)
}

func (s *Service) ListTeamRepositories(ctx context.Context, actor repository.Principal, teamID string) ([]TeamRepositoryGrant, error) {
	store, err := teamStore(s)
	if err != nil {
		return nil, err
	}
	team, err := store.FindTeamByID(ctx, teamID)
	if err != nil {
		return nil, ErrTeamNotFound
	}
	if err := s.requireTeamManager(ctx, actor, team); err != nil {
		return nil, err
	}
	return store.ListTeamRepositories(ctx, teamID)
}

// RepositoryLevelForRepository extends organization access with team grants.
// The repository service calls this before it considers direct collaborators,
// so every transport sees one decision. Team grants are scoped to the named
// repository and never become organization-wide access.
func (s *Service) RepositoryLevelForRepository(ctx context.Context, organizationID, repositoryID, userID string) (repository.Level, bool, error) {
	level, member, err := s.RepositoryLevel(ctx, organizationID, userID)
	if err != nil {
		return repository.LevelNone, false, err
	}
	store, err := teamStore(s)
	if err != nil {
		return level, member, nil
	}
	teamLevel, granted, err := store.EffectiveTeamLevel(ctx, organizationID, userID, repositoryID)
	if err != nil {
		return repository.LevelNone, false, err
	}
	if granted && teamLevel > level {
		level = teamLevel
	}
	return level, member || granted, nil
}

func (s *Service) InviteOutsideCollaborator(ctx context.Context, in OutsideInvitationInput) (OutsideInvitation, string, error) {
	if err := s.require(ctx, in.Actor, in.OrganizationID, RoleOwner); err != nil {
		return OutsideInvitation{}, "", err
	}
	if in.UserID == "" {
		return OutsideInvitation{}, "", ErrOutsideInvitation
	}
	if in.Role < repository.LevelRead || in.Role > repository.LevelAdmin {
		return OutsideInvitation{}, "", ErrInvalidTeamGrant
	}
	if _, member, err := s.store.Membership(ctx, in.OrganizationID, in.UserID); err != nil {
		return OutsideInvitation{}, "", err
	} else if member {
		return OutsideInvitation{}, "", ErrOutsideCollaborator
	}
	store, err := teamStore(s)
	if err != nil {
		return OutsideInvitation{}, "", err
	}
	token, digest, err := identity.NewToken()
	if err != nil {
		return OutsideInvitation{}, "", err
	}
	created := time.Now().Add(7 * 24 * time.Hour)
	e := s.teamEvent(in.Actor, in.Request, audit.ActionOutsideCollaboratorInvited, in.OrganizationID, in.UserID)
	e.SubjectType = audit.SubjectAccount
	e.Detail = map[string]any{"repository_id": in.RepositoryID, "role": in.Role.String()}
	invitation, err := store.CreateOutsideInvitation(ctx, NewOutsideInvitation{ID: teamID(), OrganizationID: in.OrganizationID, RepositoryID: in.RepositoryID, UserID: in.UserID, Role: in.Role, TokenHash: digest, ExpiresAt: created}, e)
	if err != nil {
		return OutsideInvitation{}, "", err
	}
	return invitation, token, nil
}

func (s *Service) AcceptOutsideCollaborator(ctx context.Context, in AcceptOutsideInvitationInput) error {
	if in.Actor.IsAnonymous() || in.Token == "" {
		return ErrOutsideInvitation
	}
	store, err := teamStore(s)
	if err != nil {
		return err
	}
	invitation, err := store.FindOutsideInvitationByToken(ctx, identity.HashToken(in.Token))
	if err != nil || invitation.ExpiresAt.Before(time.Now()) || invitation.UserID != in.Actor.UserID ||
		(in.OrganizationID != "" && invitation.OrganizationID != in.OrganizationID) {
		return ErrOutsideInvitation
	}
	actorID, kind, address, agent := audit.Actor(in.Actor.UserID, in.Actor.IsInstanceAdmin, in.Request)
	e := audit.Event{
		Action: audit.ActionRepoCollaboratorAdded, ActorID: actorID, ActorKind: kind,
		ScopeType: audit.ScopeRepository, ScopeID: invitation.RepositoryID,
		SubjectType: audit.SubjectCollaborator, SubjectID: invitation.UserID,
		SourceAddress: address, UserAgent: agent,
	}
	e.Detail = map[string]any{"repository_id": invitation.RepositoryID, "role": invitation.Role.String()}
	return store.AcceptOutsideInvitation(ctx, invitation.ID, in.Actor.UserID, e)
}

func (s *Service) requireTeamManager(ctx context.Context, actor repository.Principal, team Team) error {
	if actor.IsAnonymous() {
		return ErrTeamNotFound
	}
	role, found, err := s.store.Membership(ctx, team.OrganizationID, actor.UserID)
	if err != nil {
		return err
	}
	if !found {
		return ErrTeamNotFound
	}
	if role == RoleOwner {
		return nil
	}
	store, err := teamStore(s)
	if err != nil {
		return err
	}
	teamRole, member, err := store.TeamMembership(ctx, team.ID, actor.UserID)
	if err != nil {
		return err
	}
	if member && teamRole == TeamRoleMaintainer {
		return nil
	}
	return ErrForbidden
}

func (s *Service) teamEvent(actor repository.Principal, request audit.RequestContext, action, organizationID, subjectID string) audit.Event {
	actorID, kind, address, agent := audit.Actor(actor.UserID, actor.IsInstanceAdmin, request)
	return audit.Event{Action: action, ActorID: actorID, ActorKind: kind, ScopeType: audit.ScopeOrganization, ScopeID: organizationID, SubjectType: "team", SubjectID: subjectID, SourceAddress: address, UserAgent: agent}
}
