package repository

import "github.com/go-gitnest/GitNest/internal/identity"

// PrincipalForUser projects an identity result into the shared repository
// principal. Token restrictions are copied as authorization data and are
// evaluated by this package's decision function, never by a transport.
func PrincipalForUser(user identity.User) Principal {
	if user.ID == "" {
		return Anonymous()
	}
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
		return TokenUser(user.ID, user.IsAdmin, kind, credential.Scopes,
			string(credential.Selector), credential.SelectorOwnerID, permissions)
	}
	return User(user.ID, user.IsAdmin)
}
