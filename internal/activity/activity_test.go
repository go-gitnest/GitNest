package activity

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type fakeReader struct {
	repository []audit.Entry
	org        []audit.Entry
	more       bool
	calls      int
}

func (f *fakeReader) ForRepository(context.Context, string, int, int) ([]audit.Entry, bool, error) {
	f.calls++
	return f.repository, f.more, nil
}
func (f *fakeReader) ForOrganization(context.Context, string, int, int) ([]audit.Entry, bool, error) {
	f.calls++
	return f.org, f.more, nil
}

type fakeRepoAccess struct{ err error }

func (f fakeRepoAccess) Require(context.Context, repository.Principal, string, repository.Level) (repository.Repository, repository.Level, error) {
	if f.err != nil {
		return repository.Repository{}, repository.LevelNone, f.err
	}
	return repository.Repository{ID: "repo"}, repository.LevelRead, nil
}

type fakeOrgAccess struct{ err error }

func (f fakeOrgAccess) RequireMember(context.Context, repository.Principal, string) error {
	return f.err
}

func TestRepositoryEventsRequiresReadBeforeReadingLedger(t *testing.T) {
	reader := &fakeReader{}
	service, err := NewService(reader, fakeRepoAccess{err: repository.ErrNotFound}, fakeOrgAccess{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RepositoryEvents(context.Background(), repository.Anonymous(), "private", 10, 0); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("error = %v, want not found", err)
	}
	if reader.calls != 0 {
		t.Fatalf("ledger was read %d times after denial", reader.calls)
	}
}

func TestRepositoryEventsProjectsAuditEntries(t *testing.T) {
	reader := &fakeReader{repository: []audit.Entry{{ID: "event", Action: audit.ActionIssueClosed, ActorName: "alice", ActorKind: string(audit.ActorUser), SubjectType: audit.SubjectIssue, CreatedAt: time.Now()}}}
	service, err := NewService(reader, fakeRepoAccess{}, fakeOrgAccess{})
	if err != nil {
		t.Fatal(err)
	}
	page, err := service.RepositoryEvents(context.Background(), repository.User("alice", false), "repo", 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 1 || page.Events[0].Type != audit.ActionIssueClosed || page.Events[0].Actor != "alice" {
		t.Fatalf("events = %+v", page.Events)
	}
}

func TestOrganizationEventsRequiresMembership(t *testing.T) {
	reader := &fakeReader{}
	service, err := NewService(reader, fakeRepoAccess{}, fakeOrgAccess{err: errors.New("not a member")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.OrganizationEvents(context.Background(), repository.User("stranger", false), "org", 10, 0); err == nil {
		t.Fatal("an organization outsider read the activity feed")
	}
	if reader.calls != 0 {
		t.Fatalf("ledger was read %d times after organization denial", reader.calls)
	}
}
