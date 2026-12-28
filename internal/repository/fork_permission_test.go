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
