package organizations

import (
	"context"
	"errors"
	"testing"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type fakeStore struct {
	org     Organization
	members map[string]Role
	removed bool
}

func (f *fakeStore) Create(_ context.Context, n New, _ audit.Event) (Organization, error) {
	f.org = Organization{ID: n.ID, Login: n.Login, DisplayName: n.DisplayName}
	f.members = map[string]Role{n.OwnerID: RoleOwner}
	return f.org, nil
}
func (f *fakeStore) FindByID(context.Context, string) (Organization, error)    { return f.org, nil }
func (f *fakeStore) FindByLogin(context.Context, string) (Organization, error) { return f.org, nil }
func (f *fakeStore) UpdateProfile(_ context.Context, _ string, values map[string]string, _ audit.Event) (Organization, error) {
	if v, ok := values["display_name"]; ok {
		f.org.DisplayName = v
	}
	return f.org, nil
}
func (f *fakeStore) Membership(_ context.Context, _ string, user string) (Role, bool, error) {
	r, ok := f.members[user]
	return r, ok, nil
}
func (f *fakeStore) ListMembers(context.Context, string, string) ([]Member, error) { return nil, nil }
func (f *fakeStore) AddMember(_ context.Context, _ string, user string, role Role, _ audit.Event) error {
	if _, ok := f.members[user]; ok {
		return errors.New("duplicate")
	}
	f.members[user] = role
	return nil
}
func (f *fakeStore) ChangeRole(_ context.Context, _ string, user string, role Role, _ audit.Event) error {
	f.members[user] = role
	return nil
}
func (f *fakeStore) RemoveMember(_ context.Context, _ string, user string, _ audit.Event) error {
	if f.members[user] == RoleOwner {
		owners := 0
		for _, role := range f.members {
			if role == RoleOwner {
				owners++
			}
		}
		if owners <= 1 {
			return ErrLastOwner
		}
	}
	delete(f.members, user)
	f.removed = true
	return nil
}

func TestOrganizationOwnerAndMemberAuthorization(t *testing.T) {
	store := &fakeStore{members: map[string]Role{"owner": RoleOwner, "member": RoleMember}}
	svc := NewService(store)
	if err := svc.require(context.Background(), repository.User("member", false), "org", RoleOwner); !errors.Is(err, ErrForbidden) {
		t.Fatalf("member owner action=%v", err)
	}
	if level, ok, err := svc.RepositoryLevel(context.Background(), "org", "member"); err != nil || !ok || level != repository.LevelRead {
		t.Fatalf("member repo level=%v %v %v", level, ok, err)
	}
	if err := svc.RemoveMember(context.Background(), MemberInput{Actor: repository.User("owner", false), OrganizationID: "org", UserID: "member"}); err != nil {
		t.Fatalf("remove member: %v", err)
	}
	if _, ok, err := svc.RepositoryLevel(context.Background(), "org", "member"); err != nil || ok {
		t.Fatalf("removed member retained access: %v %v", ok, err)
	}
}

func TestOrganizationRefusesZeroOwners(t *testing.T) {
	store := &fakeStore{members: map[string]Role{"owner": RoleOwner}}
	svc := NewService(store)
	if err := svc.RemoveMember(context.Background(), MemberInput{Actor: repository.User("owner", false), OrganizationID: "org", UserID: "owner"}); !errors.Is(err, ErrLastOwner) {
		t.Fatalf("removing last owner=%v", err)
	}
}
