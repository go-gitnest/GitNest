package repository

import (
	"testing"

	"github.com/go-gitnest/GitNest/internal/permission"
)

func TestDeployKeyAuthorizationIsRepositoryScopedAndReadOnly(t *testing.T) {
	key := DeployKeyPrincipal("repo-1", true)
	target := AuthorizationTarget{RepositoryID: "repo-1", Visibility: VisibilityPrivate}
	if decision := Authorize(key, target, permission.Contents, LevelRead, LevelNone); !decision.Allowed {
		t.Fatalf("read-only deploy key could not read its repository: %#v", decision)
	}
	if decision := Authorize(key, target, permission.Contents, LevelWrite, LevelNone); decision.Allowed {
		t.Fatal("read-only deploy key could push")
	}
	other := target
	other.RepositoryID = "repo-2"
	if decision := Authorize(key, other, permission.Contents, LevelRead, LevelNone); decision.Allowed {
		t.Fatal("deploy key read another repository")
	}
}
