package organizations

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type teamTestStore struct {
	members      map[string]Role
	teams        map[string]Team
	teamMembers  map[string]map[string]TeamRole
	grants       map[string]repository.Level
	invitations  map[string]OutsideInvitation
	inviteTokens map[string]string
	collaborator map[string]repository.Level
}

func newTeamTestStore() *teamTestStore {
	return &teamTestStore{
		members: map[string]Role{"owner": RoleOwner, "member": RoleMember, "outside": ""},
		teams:   map[string]Team{}, teamMembers: map[string]map[string]TeamRole{}, grants: map[string]repository.Level{},
		invitations: map[string]OutsideInvitation{}, inviteTokens: map[string]string{}, collaborator: map[string]repository.Level{},
	}
}

func (f *teamTestStore) Create(context.Context, New, audit.Event) (Organization, error) {
	return Organization{}, nil
}
func (f *teamTestStore) FindByID(context.Context, string) (Organization, error) {
	return Organization{}, nil
}
func (f *teamTestStore) FindByLogin(context.Context, string) (Organization, error) {
	return Organization{}, nil
}
func (f *teamTestStore) UpdateProfile(context.Context, string, map[string]string, audit.Event) (Organization, error) {
	return Organization{}, nil
}
func (f *teamTestStore) Membership(_ context.Context, _, user string) (Role, bool, error) {
	role, found := f.members[user]
	return role, found && role != "", nil
}
func (f *teamTestStore) ListMembers(context.Context, string, string) ([]Member, error) {
	return nil, nil
}
func (f *teamTestStore) AddMember(_ context.Context, _, user string, role Role, _ audit.Event) error {
	f.members[user] = role
	return nil
}
func (f *teamTestStore) ChangeRole(_ context.Context, _, user string, role Role, _ audit.Event) error {
	f.members[user] = role
	return nil
}
func (f *teamTestStore) RemoveMember(_ context.Context, _, user string, _ audit.Event) error {
	delete(f.members, user)
	return nil
}

func (f *teamTestStore) CreateTeam(_ context.Context, n NewTeam, _ audit.Event) (Team, error) {
	team := Team{ID: n.ID, OrganizationID: n.OrganizationID, Name: n.Name, Slug: n.Slug, Description: n.Description, Visibility: n.Visibility, ParentTeamID: n.ParentTeamID}
	f.teams[team.ID] = team
	f.teamMembers[team.ID] = map[string]TeamRole{}
	return team, nil
}
func (f *teamTestStore) FindTeamByID(_ context.Context, id string) (Team, error) {
	team, ok := f.teams[id]
	if !ok {
		return Team{}, ErrTeamNotFound
	}
	return team, nil
}
func (f *teamTestStore) FindTeamBySlug(_ context.Context, org, slug string) (Team, error) {
	for _, team := range f.teams {
		if team.OrganizationID == org && team.Slug == slug {
			return team, nil
		}
	}
	return Team{}, ErrTeamNotFound
}
func (f *teamTestStore) ListTeams(_ context.Context, org string) ([]Team, error) {
	var out []Team
	for _, team := range f.teams {
		if team.OrganizationID == org {
			out = append(out, team)
		}
	}
	return out, nil
}
func (f *teamTestStore) UpdateTeam(_ context.Context, id string, values map[string]string, _ audit.Event) (Team, error) {
	team, err := f.FindTeamByID(context.Background(), id)
	if err != nil {
		return Team{}, err
	}
	if value, ok := values["name"]; ok {
		team.Name = value
	}
	if value, ok := values["slug"]; ok {
		team.Slug = value
	}
	if value, ok := values["description"]; ok {
		team.Description = value
	}
	if value, ok := values["visibility"]; ok {
		team.Visibility = TeamVisibility(value)
	}
	f.teams[id] = team
	return team, nil
}
func (f *teamTestStore) DeleteTeam(_ context.Context, id string, _ audit.Event) error {
	team, err := f.FindTeamByID(context.Background(), id)
	if err != nil {
		return err
	}
	if team.IsOwners {
		return ErrOwnersTeamProtected
	}
	delete(f.teams, id)
	delete(f.teamMembers, id)
	for key := range f.grants {
		if len(key) >= len(id)+1 && key[:len(id)+1] == id+"|" {
			delete(f.grants, key)
		}
	}
	for childID, child := range f.teams {
		if child.ParentTeamID == id {
			child.ParentTeamID = ""
			f.teams[childID] = child
		}
	}
	return nil
}
func (f *teamTestStore) AddTeamMember(_ context.Context, team, user string, role TeamRole, _ audit.Event) error {
	if _, ok := f.teamMembers[team][user]; ok {
		return ErrTeamMemberExists
	}
	f.teamMembers[team][user] = role
	return nil
}
func (f *teamTestStore) ListTeamMembers(_ context.Context, team string) ([]TeamMember, error) {
	var members []TeamMember
	for user, role := range f.teamMembers[team] {
		members = append(members, TeamMember{TeamID: team, UserID: user, Role: role})
	}
	return members, nil
}
func (f *teamTestStore) ChangeTeamMemberRole(_ context.Context, team, user string, role TeamRole, _ audit.Event) error {
	if _, ok := f.teamMembers[team][user]; !ok {
		return ErrTeamMemberNotFound
	}
	f.teamMembers[team][user] = role
	return nil
}
func (f *teamTestStore) RemoveTeamMember(_ context.Context, team, user string, _ audit.Event) error {
	if _, ok := f.teamMembers[team][user]; !ok {
		return ErrTeamMemberNotFound
	}
	delete(f.teamMembers[team], user)
	return nil
}
func (f *teamTestStore) TeamMembership(_ context.Context, team, user string) (TeamRole, bool, error) {
	role, ok := f.teamMembers[team][user]
	return role, ok, nil
}
func (f *teamTestStore) SetTeamParent(_ context.Context, team, parent string, _ audit.Event) error {
	value := f.teams[team]
	value.ParentTeamID = parent
	f.teams[team] = value
	return nil
}
func (f *teamTestStore) GrantTeamRepository(_ context.Context, team, repo string, role repository.Level, _ audit.Event) error {
	f.grants[team+"|"+repo] = role
	return nil
}
func (f *teamTestStore) RevokeTeamRepository(_ context.Context, team, repo string, _ audit.Event) error {
	key := team + "|" + repo
	if _, ok := f.grants[key]; !ok {
		return ErrRepositoryNotFound
	}
	delete(f.grants, key)
	return nil
}
func (f *teamTestStore) ListTeamRepositories(_ context.Context, team string) ([]TeamRepositoryGrant, error) {
	grants := []TeamRepositoryGrant{}
	for key, role := range f.grants {
		parts := strings.SplitN(key, "|", 2)
		if len(parts) == 2 && parts[0] == team {
			grants = append(grants, TeamRepositoryGrant{TeamID: team, RepositoryID: parts[1], Role: role})
		}
	}
	sort.Slice(grants, func(i, j int) bool { return grants[i].RepositoryID < grants[j].RepositoryID })
	return grants, nil
}
func (f *teamTestStore) EffectiveTeamLevel(_ context.Context, org, user, repo string) (repository.Level, bool, error) {
	best := repository.LevelNone
	found := false
	for id, team := range f.teams {
		if team.OrganizationID != org {
			continue
		}
		if _, ok := f.teamMembers[id][user]; !ok {
			continue
		}
		for current := id; current != ""; {
			if level, ok := f.grants[current+"|"+repo]; ok && level > best {
				best, found = level, true
			}
			current = f.teams[current].ParentTeamID
		}
	}
	return best, found, nil
}
func (f *teamTestStore) CreateOutsideInvitation(_ context.Context, n NewOutsideInvitation, _ audit.Event) (OutsideInvitation, error) {
	invitation := OutsideInvitation{ID: n.ID, OrganizationID: n.OrganizationID, RepositoryID: n.RepositoryID, UserID: n.UserID, Role: n.Role, ExpiresAt: n.ExpiresAt, CreatedAt: time.Now()}
	f.invitations[n.ID] = invitation
	f.inviteTokens[string(n.TokenHash)] = n.ID
	return invitation, nil
}
func (f *teamTestStore) FindOutsideInvitationByToken(_ context.Context, digest []byte) (OutsideInvitation, error) {
	id, ok := f.inviteTokens[string(digest)]
	if !ok {
		return OutsideInvitation{}, ErrOutsideInvitation
	}
	return f.invitations[id], nil
}
func (f *teamTestStore) AcceptOutsideInvitation(_ context.Context, id, user string, _ audit.Event) error {
	invitation, ok := f.invitations[id]
	if !ok || invitation.UserID != user {
		return ErrOutsideInvitation
	}
	f.collaborator[invitation.RepositoryID+"|"+user] = invitation.Role
	delete(f.invitations, id)
	return nil
}

func TestTeamsDeriveSlugsAndInheritParentGrants(t *testing.T) {
	store := newTeamTestStore()
	service := NewService(store)
	parent, err := service.CreateTeam(context.Background(), TeamCreateInput{Actor: repository.User("owner", false), OrganizationID: "org", Name: "Platform Engineering", Visibility: TeamVisibilityClosed})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	child, err := service.CreateTeam(context.Background(), TeamCreateInput{Actor: repository.User("owner", false), OrganizationID: "org", Name: "API", ParentTeamID: parent.ID})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	if parent.Slug != "platform-engineering" || child.Slug != "api" {
		t.Fatalf("derived slugs = %q and %q", parent.Slug, child.Slug)
	}
	if err := service.AddTeamMember(context.Background(), TeamMemberInput{Actor: repository.User("owner", false), TeamID: child.ID, UserID: "member", Role: TeamRoleMember}); err != nil {
		t.Fatalf("add child member: %v", err)
	}
	if err := service.GrantTeamRepository(context.Background(), TeamRepositoryInput{Actor: repository.User("owner", false), TeamID: parent.ID, RepositoryID: "repo", Role: repository.LevelWrite}); err != nil {
		t.Fatalf("grant parent: %v", err)
	}
	level, granted, err := service.RepositoryLevelForRepository(context.Background(), "org", "repo", "member")
	if err != nil || !granted || level != repository.LevelWrite {
		t.Fatalf("inherited level = %v, %v, %v", level, granted, err)
	}
}

func TestTeamsDeniedPathsCycleAndOwnersProtection(t *testing.T) {
	store := newTeamTestStore()
	service := NewService(store)
	if _, err := service.CreateTeam(context.Background(), TeamCreateInput{Actor: repository.User("member", false), OrganizationID: "org", Name: "Denied"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("member created team: %v", err)
	}
	first, _ := service.CreateTeam(context.Background(), TeamCreateInput{Actor: repository.User("owner", false), OrganizationID: "org", Name: "First"})
	second, _ := service.CreateTeam(context.Background(), TeamCreateInput{Actor: repository.User("owner", false), OrganizationID: "org", Name: "Second", ParentTeamID: first.ID})
	if err := service.SetTeamParent(context.Background(), TeamParentInput{Actor: repository.User("owner", false), TeamID: first.ID, ParentTeamID: second.ID}); !errors.Is(err, ErrTeamCycle) {
		t.Fatalf("cycle accepted: %v", err)
	}
	owners := Team{ID: "owners", OrganizationID: "org", Name: "Owners", Slug: "owners", Visibility: TeamVisibilitySecret, IsOwners: true}
	store.teams[owners.ID] = owners
	store.teamMembers[owners.ID] = map[string]TeamRole{"owner": TeamRoleMaintainer}
	if err := service.DeleteTeam(context.Background(), repository.User("owner", false), owners.ID, audit.RequestContext{}); !errors.Is(err, ErrOwnersTeamProtected) {
		t.Fatalf("owners team deleted: %v", err)
	}
}

func TestOutsideInvitationAcceptanceIsConfinedToOneRepository(t *testing.T) {
	store := newTeamTestStore()
	service := NewService(store)
	invitation, token, err := service.InviteOutsideCollaborator(context.Background(), OutsideInvitationInput{Actor: repository.User("owner", false), OrganizationID: "org", RepositoryID: "repo-a", UserID: "outside", Role: repository.LevelRead})
	if err != nil || invitation.RepositoryID != "repo-a" || token == "" {
		t.Fatalf("invite = %#v, %q, %v", invitation, token, err)
	}
	if err := service.AcceptOutsideCollaborator(context.Background(), AcceptOutsideInvitationInput{Actor: repository.User("outside", false), Token: token}); err != nil {
		t.Fatalf("accept invitation: %v", err)
	}
	if store.collaborator["repo-a|outside"] != repository.LevelRead {
		t.Fatal("accepted invitation did not create the repository grant")
	}
	if _, found := store.collaborator["repo-b|outside"]; found {
		t.Fatal("outside collaborator received access to an ungranted repository")
	}
	if err := service.AcceptOutsideCollaborator(context.Background(), AcceptOutsideInvitationInput{Actor: repository.User("outside", false), Token: token}); !errors.Is(err, ErrOutsideInvitation) {
		t.Fatalf("accepted invitation reused: %v", err)
	}
}
