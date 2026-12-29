// Package organizations owns organization profiles, direct membership, and
// the authorization inherited by organization-owned repositories.
package organizations

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/permission"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

type Role string

const (
	RoleOwner  Role = "owner"
	RoleMember Role = "member"
)

type Organization struct {
	ID          string
	Login       string
	DisplayName string
	AvatarURL   string
	Bio         string
	Location    string
	Website     string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type Member struct {
	OrganizationID string
	UserID         string
	Username       string
	Email          string
	Role           Role
	CreatedAt      time.Time
}

type CreateInput struct {
	Actor                                                 repository.Principal
	Login, DisplayName, AvatarURL, Bio, Location, Website string
	Request                                               audit.RequestContext
}
type ProfileInput struct {
	Actor                                          repository.Principal
	OrganizationID                                 string
	DisplayName, AvatarURL, Bio, Location, Website *string
	Request                                        audit.RequestContext
}
type MemberInput struct {
	Actor                  repository.Principal
	OrganizationID, UserID string
	Role                   Role
	Request                audit.RequestContext
}
type MemberListInput struct {
	Actor                  repository.Principal
	OrganizationID, Search string
}

var (
	ErrNotFound       = errors.New("organization not found")
	ErrForbidden      = errors.New("you do not have permission to manage this organization")
	ErrAnonymous      = errors.New("this action requires an account")
	ErrLoginTaken     = errors.New("organization login is already taken")
	ErrMemberExists   = errors.New("organization member already exists")
	ErrInvalidRole    = errors.New("organization role must be owner or member")
	ErrLastOwner      = errors.New("an organization must retain at least one owner")
	ErrMemberNotFound = errors.New("organization member not found")
)

type New struct{ ID, Login, LoginFolded, DisplayName, AvatarURL, Bio, Location, Website, OwnerID string }

type Store interface {
	Create(context.Context, New, audit.Event) (Organization, error)
	FindByID(context.Context, string) (Organization, error)
	FindByLogin(context.Context, string) (Organization, error)
	UpdateProfile(context.Context, string, map[string]string, audit.Event) (Organization, error)
	Membership(context.Context, string, string) (Role, bool, error)
	ListMembers(context.Context, string, string) ([]Member, error)
	AddMember(context.Context, string, string, Role, audit.Event) error
	ChangeRole(context.Context, string, string, Role, audit.Event) error
	RemoveMember(context.Context, string, string, audit.Event) error
}

type Service struct{ store Store }

func NewService(store Store) *Service { return &Service{store: store} }

func newID() string {
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}

func (s *Service) Create(ctx context.Context, in CreateInput) (Organization, error) {
	if in.Actor.IsAnonymous() {
		return Organization{}, ErrAnonymous
	}
	login := strings.TrimSpace(in.Login)
	if err := identity.ValidateUsername(login); err != nil {
		return Organization{}, err
	}
	if strings.TrimSpace(in.DisplayName) == "" {
		in.DisplayName = login
	}
	if err := validateProfile(in.DisplayName, in.AvatarURL, in.Bio, in.Location, in.Website); err != nil {
		return Organization{}, err
	}
	id := newID()
	e := s.event(in.Actor, in.Request, audit.ActionOrganizationCreated, id, "organization")
	e.Detail = map[string]any{"login": login}
	return s.store.Create(ctx, New{ID: id, Login: login, LoginFolded: identity.FoldName(login), DisplayName: strings.TrimSpace(in.DisplayName), AvatarURL: strings.TrimSpace(in.AvatarURL), Bio: in.Bio, Location: in.Location, Website: in.Website, OwnerID: in.Actor.UserID}, e)
}

func validateProfile(display, avatar, bio, location, website string) error {
	if len(display) > 255 {
		return errors.New("display name must be at most 255 characters")
	}
	if len(avatar) > 2048 {
		return errors.New("avatar URL must be at most 2048 characters")
	}
	if len(bio) > 65536 {
		return errors.New("bio must be at most 65536 characters")
	}
	if len(location) > 255 {
		return errors.New("location must be at most 255 characters")
	}
	if len(website) > 2048 {
		return errors.New("website must be at most 2048 characters")
	}
	return nil
}

func (s *Service) Get(ctx context.Context, actor repository.Principal, login string) (Organization, error) {
	org, err := s.store.FindByLogin(ctx, identity.FoldName(strings.TrimSpace(login)))
	if err != nil {
		return Organization{}, err
	}
	return org, nil
}

// OwnerByUsername is the owner-segment resolver used by HTTP transports.
func (s *Service) OwnerByUsername(ctx context.Context, login string) (Organization, error) {
	return s.Get(ctx, repository.Anonymous(), login)
}

func (s *Service) UpdateProfile(ctx context.Context, in ProfileInput) (Organization, error) {
	if err := s.require(ctx, in.Actor, in.OrganizationID, RoleOwner); err != nil {
		return Organization{}, err
	}
	values := map[string]string{}
	if in.DisplayName != nil {
		values["display_name"] = strings.TrimSpace(*in.DisplayName)
	}
	if in.AvatarURL != nil {
		values["avatar_url"] = strings.TrimSpace(*in.AvatarURL)
	}
	if in.Bio != nil {
		values["bio"] = *in.Bio
	}
	if in.Location != nil {
		values["location"] = *in.Location
	}
	if in.Website != nil {
		values["website"] = *in.Website
	}
	if value, ok := values["display_name"]; ok && len(value) > 255 {
		return Organization{}, errors.New("display name must be at most 255 characters")
	}
	if value, ok := values["avatar_url"]; ok && len(value) > 2048 {
		return Organization{}, errors.New("avatar URL must be at most 2048 characters")
	}
	if value, ok := values["bio"]; ok && len(value) > 65536 {
		return Organization{}, errors.New("bio must be at most 65536 characters")
	}
	if value, ok := values["location"]; ok && len(value) > 255 {
		return Organization{}, errors.New("location must be at most 255 characters")
	}
	if value, ok := values["website"]; ok && len(value) > 2048 {
		return Organization{}, errors.New("website must be at most 2048 characters")
	}
	e := s.event(in.Actor, in.Request, audit.ActionOrganizationProfileUpdated, in.OrganizationID, "organization")
	return s.store.UpdateProfile(ctx, in.OrganizationID, values, e)
}

func (s *Service) ListMembers(ctx context.Context, in MemberListInput) ([]Member, error) {
	if in.Actor.IsAnonymous() {
		return nil, ErrNotFound
	}
	// Member lists are readable by current members. This avoids exposing private
	// membership while retaining a useful profile for anonymous readers.
	if err := s.require(ctx, in.Actor, in.OrganizationID, RoleMember); err != nil {
		return nil, err
	}
	return s.store.ListMembers(ctx, in.OrganizationID, strings.TrimSpace(in.Search))
}

// RequireMember applies the shared organization membership decision to a read
// surface that does not need to load the member list itself.
func (s *Service) RequireMember(ctx context.Context, actor repository.Principal, organizationID string) error {
	return s.require(ctx, actor, organizationID, RoleMember)
}

func (s *Service) RequireOwner(ctx context.Context, actor repository.Principal, organizationID string) error {
	return s.require(ctx, actor, organizationID, RoleOwner)
}

func (s *Service) AddMember(ctx context.Context, in MemberInput) error {
	if err := s.require(ctx, in.Actor, in.OrganizationID, RoleOwner); err != nil {
		return err
	}
	if in.UserID == "" {
		return ErrMemberNotFound
	}
	if in.Role != RoleOwner && in.Role != RoleMember {
		return ErrInvalidRole
	}
	e := s.event(in.Actor, in.Request, audit.ActionOrganizationMemberAdded, in.OrganizationID, "membership")
	e.SubjectID = in.UserID
	e.Detail = map[string]any{"role": in.Role}
	return s.store.AddMember(ctx, in.OrganizationID, in.UserID, in.Role, e)
}

func (s *Service) ChangeRole(ctx context.Context, in MemberInput) error {
	if err := s.require(ctx, in.Actor, in.OrganizationID, RoleOwner); err != nil {
		return err
	}
	if in.Role != RoleOwner && in.Role != RoleMember {
		return ErrInvalidRole
	}
	current, found, err := s.store.Membership(ctx, in.OrganizationID, in.UserID)
	if err != nil {
		return err
	}
	if !found {
		return ErrMemberNotFound
	}
	if current == in.Role {
		return nil
	}
	e := s.event(in.Actor, in.Request, audit.ActionOrganizationMemberRoleChanged, in.OrganizationID, "membership")
	e.SubjectID = in.UserID
	e.Detail = map[string]any{"role": audit.Change{From: current, To: in.Role}}
	return s.store.ChangeRole(ctx, in.OrganizationID, in.UserID, in.Role, e)
}

func (s *Service) RemoveMember(ctx context.Context, in MemberInput) error {
	if err := s.require(ctx, in.Actor, in.OrganizationID, RoleOwner); err != nil {
		return err
	}
	current, found, err := s.store.Membership(ctx, in.OrganizationID, in.UserID)
	if err != nil {
		return err
	}
	if !found {
		return ErrMemberNotFound
	}
	_ = current
	e := s.event(in.Actor, in.Request, audit.ActionOrganizationMemberRemoved, in.OrganizationID, "membership")
	e.SubjectID = in.UserID
	return s.store.RemoveMember(ctx, in.OrganizationID, in.UserID, e)
}

func (s *Service) require(ctx context.Context, actor repository.Principal, orgID string, required Role) error {
	if actor.IsAnonymous() {
		return ErrNotFound
	}
	var level repository.Level
	if actor.UserID != "" {
		resolved, found, err := s.RepositoryLevel(ctx, orgID, actor.UserID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		level = resolved
	}
	need := repository.LevelRead
	if required == RoleOwner {
		need = repository.LevelOwner
	}
	decision := repository.Authorize(actor, repository.AuthorizationTarget{OrganizationID: orgID},
		permission.Organization, need, level)
	if decision.Allowed {
		return nil
	}
	if decision.Level == repository.LevelNone && actor.UserID == "" {
		return ErrNotFound
	}
	return ErrForbidden
}

// RepositoryLevel implements repository.OrganizationAccess. Membership is
// evaluated at request time, so removal revokes access without stale grants.
func (s *Service) RepositoryLevel(ctx context.Context, organizationID, userID string) (repository.Level, bool, error) {
	role, found, err := s.store.Membership(ctx, organizationID, userID)
	if err != nil || !found {
		return repository.LevelNone, found, err
	}
	if role == RoleOwner {
		return repository.LevelOwner, true, nil
	}
	return repository.LevelRead, true, nil
}

func (s *Service) event(actor repository.Principal, request audit.RequestContext, action, scope, subject string) audit.Event {
	actorID, kind, address, agent := actor.AuditActor(request)
	return audit.Event{Action: action, ActorID: actorID, ActorKind: kind, ScopeType: audit.ScopeOrganization, ScopeID: scope, SubjectType: subject, SubjectID: scope, SourceAddress: address, UserAgent: agent}
}
