package app

import (
	"context"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/organizations"
)

// ownerLookup presents users and organizations through the owner-segment
// contract used by the HTTP transports. Organizations are marked on the
// returned identity so the repository service can select its organization
// namespace without a second authorization implementation.
type ownerLookup struct {
	accounts *identity.Service
	orgs     *organizations.Service
}

func (o ownerLookup) OwnerByUsername(ctx context.Context, name string) (identity.User, error) {
	if user, err := o.accounts.OwnerByUsername(ctx, name); err == nil {
		return user, nil
	}
	org, err := o.orgs.OwnerByUsername(ctx, name)
	if err != nil {
		return identity.User{}, identity.ErrInvalidCredentials
	}
	return identity.User{ID: org.ID, Username: org.Login, Status: identity.StatusActive, IsOrganization: true}, nil
}

func (o ownerLookup) AccountByID(ctx context.Context, id string) (identity.User, error) {
	return o.accounts.AccountByID(ctx, id)
}
