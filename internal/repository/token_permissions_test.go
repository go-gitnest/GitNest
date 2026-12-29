package repository

import (
	"context"
	"errors"
	"testing"
)

func TestClassicTokenWithoutRepoCannotPush(t *testing.T) {
	f := newFixture(t)
	viewer := TokenUser(f.ownerID, false, CredentialClassicToken, []string{"read:org"}, "", "", nil)
	if _, _, err := f.service.ResolveAndRequire(context.Background(), viewer, f.ownerID, f.private.Name, LevelWrite); !errors.Is(err, ErrNotFound) {
		t.Fatalf("classic token without repo push = %v, want ErrNotFound", err)
	}
	if _, _, err := f.service.ResolveAndRequire(context.Background(), viewer, f.ownerID, f.public.Name, LevelRead); err != nil {
		t.Fatalf("classic token public read = %v", err)
	}
	if _, _, err := f.service.ResolveAndRequire(context.Background(), viewer, f.ownerID, f.public.Name, LevelWrite); !errors.Is(err, ErrForbidden) && !errors.Is(err, ErrNotFound) {
		t.Fatalf("classic token public push = %v, want denial", err)
	}
}

func TestFineGrainedSelectedRepositoryIsDeniedElsewhere(t *testing.T) {
	f := newFixture(t)
	other, err := f.service.Create(context.Background(), CreateInput{
		Actor: f.owner, OwnerID: f.ownerID, Name: "other-private",
	})
	if err != nil {
		t.Fatal(err)
	}
	viewer := TokenUser(f.ownerID, false, CredentialFineGrainedToken, nil,
		"selected_repositories", "", []TokenRepositoryPermission{{
			Resource: "contents", Level: "write", RepositoryID: f.private.ID,
		}})
	if _, _, err := f.service.ResolveAndRequire(context.Background(), viewer, f.ownerID, f.private.Name, LevelWrite); err != nil {
		t.Fatalf("selected repository write = %v", err)
	}
	if _, _, err := f.service.ResolveAndRequire(context.Background(), viewer, f.ownerID, other.Name, LevelRead); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unselected repository read = %v, want ErrNotFound", err)
	}
}
