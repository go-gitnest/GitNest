package repository

import (
	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identity"
)

func (p Principal) AuditActor(request audit.RequestContext) (string, audit.ActorKind, string, string) {
	id, kind, address, agent := audit.Actor(p.UserID, p.IsInstanceAdmin, request)
	switch p.Kind {
	case KindMachineUser:
		kind = audit.ActorMachineUser
	case KindDeployKey:
		kind = audit.ActorDeployKey
	case KindAppInstallation:
		kind = audit.ActorInstallation
	case KindAnonymous:
		kind = audit.ActorAnonymous
	}
	return id, kind, address, agent
}

// PrincipalForUser projects an identity result into the shared repository
// principal. Token restrictions are copied as authorization data and are
// evaluated by this package's decision function, never by a transport.
func PrincipalForUser(user identity.User) Principal {
	if user.ID == "" {
		return Anonymous()
	}
	principal := User(user.ID, user.IsAdmin)
	if credential := user.TokenCredential; credential != nil {
		kind := CredentialKind(credential.Kind)
		if kind == "" {
			kind = CredentialClassicToken
		}
		permissions := make([]TokenRepositoryPermission, 0, len(credential.Permissions))
		for _, permission := range credential.Permissions {
			permissions = append(permissions, TokenRepositoryPermission{
				Resource: permission.Resource, Level: permission.Level,
				RepositoryID: permission.RepositoryID, OwnerID: permission.OwnerID,
			})
		}
		principal = TokenUser(user.ID, user.IsAdmin, kind, credential.Scopes,
			string(credential.Selector), credential.SelectorOwnerID, permissions)
	}
	if user.MachineOrganizationID != "" {
		principal.Kind = KindMachineUser
		principal.IsInstanceAdmin = false
	}
	return principal
}

// PrincipalForCredential projects an authenticated API or Git credential
// into the access service's representation.
func PrincipalForCredential(credential identity.AccessCredential) Principal {
	if credential.Installation != nil {
		return Principal{Kind: KindAppInstallation, installation: credential.Installation}
	}
	return PrincipalForUser(credential.User)
}

// PrincipalForToken keeps the legacy PAT resolver seam usable by transports
// whose account adapter returns the token metadata separately.
func PrincipalForToken(user identity.User, token identity.Token) Principal {
	if user.TokenCredential == nil {
		user.TokenCredential = &identity.TokenCredential{
			Kind: token.Kind, Scopes: token.Scopes, Selector: token.Selector,
			SelectorOwnerID: token.SelectorOwnerID, Permissions: token.Permissions,
		}
	}
	return PrincipalForUser(user)
}

// ApplicationAuthor identifies the app acting through this installation.
func (p Principal) ApplicationAuthor() (id, slug string) {
	if p.installation != nil {
		return p.installation.AppID, p.installation.AppSlug
	}
	return "", ""
}
