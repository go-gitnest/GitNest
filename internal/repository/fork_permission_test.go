package repository

import (
	"context"
	"errors"
	"testing"
	"time"
)

type scopedOrganizationAccess struct {
	levels map[string]Level
}

func (a scopedOrganizationAccess) RepositoryLevel(context.Context, string, string) (Level, bool, error) {
	return LevelNone, false, nil
}
func (a scopedOrganizationAccess) RepositoryLevelForRepository(_ context.Context, _, repoID, userID string) (Level, bool, error) {
	level, ok := a.levels[repoID+"|"+userID]
	return level, ok, nil
}

func TestPrivateForkInheritsOutsideCollaboratorAndTeamGrantsFromUpstream(t *testing.T) {
	store := newFakeStore()
	now := time.Unix(0, 0).UTC()
	store.repositories = []Repository{
		{ID: "upstream", OwnerID: "owner", OrganizationID: "org", Name: "source", Visibility: VisibilityPrivate, StorageID: "storage-a", CreatedAt: now, UpdatedAt: now},
		{ID: "fork", OwnerID: "fork-owner", Name: "copy", Visibility: VisibilityPrivate, UpstreamID: "upstream", StorageID: "storage-b", CreatedAt: now, UpdatedAt: now},
	}
	store.folded["upstream"] = "source"
	store.folded["fork"] = "copy"
	store.grants[grantKey("upstream", "outside")] = LevelRead
	store.grants[grantKey("unrelated", "outside")] = LevelAdmin
	svc := NewService(store).WithOrganizationAccess(scopedOrganizationAccess{levels: map[string]Level{"upstream|teammate": LevelWrite}})

	if _, level, err := svc.ResolveByID(context.Background(), User("outside", false), "fork"); err != nil || level != LevelRead {
		t.Fatalf("outside collaborator fork access = %v, %v", level, err)
	}
	if _, level, err := svc.ResolveByID(context.Background(), User("teammate", false), "fork"); err != nil || level != LevelWrite {
		t.Fatalf("team fork access = %v, %v", level, err)
	}
	if _, _, err := svc.ResolveByID(context.Background(), User("stranger", false), "fork"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unrelated account saw private fork: %v", err)
	}
}

func (f *fakeStore) ListForks(_ context.Context, upstreamID string) ([]Fork, error) {
	forks := make([]Fork, 0)
	for _, row := range f.repositories {
		if row.UpstreamID == upstreamID {
			forks = append(forks, Fork{Repository: row, Owner: row.OwnerID})
		}
	}
	return forks, nil
}

func TestForkListingFiltersPrivateForksBeforePaging(t *testing.T) {
	store := newFakeStore()
	now := time.Unix(0, 0).UTC()
	store.repositories = []Repository{
		{ID: "upstream", OwnerID: "owner", Name: "source", Visibility: VisibilityPublic, StorageID: "storage-a", CreatedAt: now, UpdatedAt: now},
		{ID: "public-fork", OwnerID: "fork-owner", Name: "public-copy", Visibility: VisibilityPublic, UpstreamID: "upstream", StorageID: "storage-b", CreatedAt: now, UpdatedAt: now},
		{ID: "private-fork", OwnerID: "private-owner", Name: "private-copy", Visibility: VisibilityPrivate, UpstreamID: "upstream", StorageID: "storage-c", CreatedAt: now, UpdatedAt: now},
	}
	store.folded["upstream"] = "source"
	store.folded["public-fork"] = "public-copy"
	store.folded["private-fork"] = "private-copy"
	service := NewService(store)
	page, err := service.ListForks(context.Background(), Anonymous(), "upstream", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Forks) != 1 || page.Forks[0].Repository.ID != "public-fork" || page.HasMore {
		t.Fatalf("anonymous forks = %+v, more=%v", page.Forks, page.HasMore)
	}
}
