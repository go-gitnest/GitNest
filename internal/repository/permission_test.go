package repository

import (
	"context"
	"testing"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/permission"
)

func TestW411PermissionMatrix(t *testing.T) {
	target := AuthorizationTarget{RepositoryID: "repo", OrganizationID: "org", Visibility: VisibilityPrivate}
	org := AuthorizationTarget{OrganizationID: "org"}
	scopes := []string{identity.ScopeRepo, identity.ScopeWritePackages, identity.ScopeReadOrg}
	fine := []TokenRepositoryPermission{
		{Resource: permission.Contents, Level: "write", OwnerID: "org"},
		{Resource: permission.Issues, Level: "write", OwnerID: "org"},
		{Resource: permission.Packages, Level: "write", OwnerID: "org"},
		{Resource: permission.Organization, Level: "read", OwnerID: "org"},
	}
	app := func(orgID, repoID string, grants map[string]string) Principal {
		return PrincipalForCredential(identity.AccessCredential{Installation: &identity.InstallationCredential{
			OrganizationID: orgID, RepositoryIDs: []string{repoID}, Permissions: grants,
		}})
	}
	cases := []struct {
		name         string
		allowed      Principal
		denied       Principal
		allowedGrant Level
		deniedGrant  Level
		deniedReason DecisionReason
	}{
		{"user", User("owner", false), User("outsider", false), LevelOwner, LevelNone, ReasonUserGrant},
		{"classic", TokenUser("owner", false, CredentialClassicToken, scopes, "", "", nil),
			TokenUser("owner", false, CredentialClassicToken, []string{identity.ScopeWorkflow}, "", "", nil),
			LevelOwner, LevelOwner, ReasonScope},
		{"fine-grained", TokenUser("owner", false, CredentialFineGrainedToken, nil, "owner", "org", fine),
			TokenUser("owner", false, CredentialFineGrainedToken, nil, "owner", "other-org", fine),
			LevelOwner, LevelOwner, ReasonSelection},
		{"oauth", TokenUser("owner", false, CredentialOAuthToken, scopes, "", "", nil),
			TokenUser("owner", false, CredentialOAuthToken, []string{identity.ScopeReadUser}, "", "", nil),
			LevelOwner, LevelOwner, ReasonScope},
		{"installation", app("org", "repo", map[string]string{
			permission.Contents: "write", permission.Issues: "write", permission.Packages: "write", permission.Organization: "read",
		}), app("other-org", "repo", map[string]string{permission.Contents: "write"}),
			LevelNone, LevelOwner, ReasonSelection},
	}
	operations := []struct {
		name, resource string
		target         AuthorizationTarget
		level          Level
	}{
		{"repo read", permission.Contents, target, LevelRead},
		{"repo write", permission.Contents, target, LevelWrite},
		{"issue write", permission.Issues, target, LevelWrite},
		{"package write", permission.Packages, target, LevelWrite},
		{"org read", permission.Organization, org, LevelRead},
	}
	for _, principal := range cases {
		for _, operation := range operations {
			t.Run(principal.name+"/"+operation.name, func(t *testing.T) {
				ok := Authorize(principal.allowed, operation.target, operation.resource, operation.level, principal.allowedGrant)
				if !ok.Allowed || ok.Reason != ReasonAllowed {
					t.Fatalf("allowed principal = %+v", ok)
				}
				denied := Authorize(principal.denied, operation.target, operation.resource, operation.level, principal.deniedGrant)
				if denied.Allowed || denied.Reason != principal.deniedReason {
					t.Fatalf("denied principal = %+v, want %q", denied, principal.deniedReason)
				}
			})
		}
	}
}

func TestW411RepositoryDecisionBoundsCredentials(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	outsider := TokenUser("reader", false, CredentialOAuthToken, []string{identity.ScopeRepo}, "", "", nil)
	repo := f.private
	if _, err := f.grant(ctx, f.owner, repo.ID, outsider.UserID, LevelRead); err != nil {
		t.Fatal(err)
	}
	decision, err := f.service.Decide(ctx, outsider, repo, permission.Contents, LevelWrite)
	if err != nil || decision.Allowed {
		t.Fatalf("a scope elevated an ordinary grant: %+v, %v", decision, err)
	}

	app := PrincipalForCredential(identity.AccessCredential{Installation: &identity.InstallationCredential{
		OwnerUserID: repo.OwnerID, RepositoryIDs: []string{repo.ID},
		Permissions: map[string]string{permission.Issues: "write"},
	}})
	decision, err = f.service.Decide(ctx, app, repo, permission.Contents, LevelRead)
	if err != nil || decision.Allowed || decision.Reason != ReasonCredentialPermission {
		t.Fatalf("issue grant reached contents: %+v, %v", decision, err)
	}
	decision, err = f.service.Decide(ctx, app, repo, permission.Issues, LevelWrite)
	if err != nil || !decision.Allowed {
		t.Fatalf("selected repository issue write: %+v, %v", decision, err)
	}
	repo.Archived = true
	decision, err = f.service.Decide(ctx, app, repo, permission.Issues, LevelWrite)
	if err != nil || decision.Allowed || decision.Reason != ReasonArchived {
		t.Fatalf("archived repository write: %+v, %v", decision, err)
	}
}
