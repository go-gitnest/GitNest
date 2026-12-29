package repository

import (
	"context"
	"slices"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/permission"
)

type DecisionReason string

const (
	ReasonAllowed              DecisionReason = "allowed"
	ReasonUnknownPermission    DecisionReason = "unknown_permission"
	ReasonUserGrant            DecisionReason = "insufficient_user_grant"
	ReasonScope                DecisionReason = "insufficient_scope"
	ReasonSelection            DecisionReason = "resource_not_selected"
	ReasonCredentialPermission DecisionReason = "insufficient_credential_permission"
	ReasonArchived             DecisionReason = "repository_archived"
)

type Decision struct {
	Allowed bool
	Level   Level
	Reason  DecisionReason
}

// AuthorizationTarget describes the resource's owning namespace and, for a
// repository-backed resource, its visibility and current repository ID.
type AuthorizationTarget struct {
	OwnerID        string
	OrganizationID string
	RepositoryID   string
	Visibility     Visibility
	Archived       bool
}

// Authorize composes the owning domain's current grant with the credential's
// restrictions. A credential can reduce a user's privileges. An installation
// has its own grant and never inherits the installing user's privileges.
func Authorize(actor Principal, target AuthorizationTarget, resource string, required, userGrant Level) Decision {
	resource = permission.Resource(resource)
	if levels, ok := permission.Lookup(resource); !ok || (required >= LevelWrite && !levels.Write) {
		return Decision{Reason: ReasonUnknownPermission}
	}
	level, reason := credentialLevel(actor, target, resource, userGrant)
	if !level.Allows(required) {
		if reason == ReasonAllowed || (actor.Kind != KindAppInstallation && actor.Kind != KindDeployKey && userGrant < required) {
			reason = ReasonUserGrant
		}
		return Decision{Level: level, Reason: reason}
	}
	if target.Archived && required == LevelWrite {
		return Decision{Level: level, Reason: ReasonArchived}
	}
	return Decision{Allowed: true, Level: level, Reason: ReasonAllowed}
}

func credentialLevel(actor Principal, target AuthorizationTarget, resource string, userGrant Level) (Level, DecisionReason) {
	if actor.Kind == KindDeployKey {
		key := actor.deployKey
		if key == nil || key.repositoryID != target.RepositoryID || target.RepositoryID == "" {
			return LevelNone, ReasonSelection
		}
		if resource != permission.Contents {
			return LevelNone, ReasonCredentialPermission
		}
		if key.readOnly {
			return LevelRead, ReasonCredentialPermission
		}
		return LevelWrite, ReasonCredentialPermission
	}
	if actor.Kind == KindAppInstallation {
		app := actor.installation
		if app == nil || !installationTargetMatches(app, target) {
			return LevelNone, ReasonSelection
		}
		return tokenPermissionLevel(app.Permissions[resource]), ReasonCredentialPermission
	}
	if userGrant == LevelNone {
		return LevelNone, ReasonUserGrant
	}
	if actor.TokenAuthorization == nil {
		return userGrant, ReasonAllowed
	}
	switch credential := actor.TokenAuthorization; credential.Kind {
	case CredentialClassicToken, CredentialOAuthToken:
		return min(userGrant, classicScopeLevel(credential.Scopes, target, resource)), ReasonScope
	case CredentialFineGrainedToken:
		if !fineGrainedSelectorMatches(actor, target) {
			return LevelNone, ReasonSelection
		}
		level := LevelNone
		for _, grant := range credential.Permissions {
			if permission.Resource(grant.Resource) != resource || (grant.RepositoryID != "" && grant.RepositoryID != target.RepositoryID) ||
				(grant.OwnerID != "" && grant.OwnerID != targetOwner(target)) {
				continue
			}
			level = max(level, tokenPermissionLevel(grant.Level))
		}
		return min(userGrant, level), ReasonCredentialPermission
	default:
		return LevelNone, ReasonCredentialPermission
	}
}

func installationTargetMatches(app *identity.InstallationCredential, target AuthorizationTarget) bool {
	if target.RepositoryID == "" {
		return target.OrganizationID != "" && app.OrganizationID == target.OrganizationID
	}
	return slices.Contains(app.RepositoryIDs, target.RepositoryID) &&
		((target.OrganizationID != "" && target.OrganizationID == app.OrganizationID) ||
			(target.OrganizationID == "" && app.OrganizationID == "" && target.OwnerID == app.OwnerUserID))
}

func targetOwner(target AuthorizationTarget) string {
	if target.OrganizationID != "" {
		return target.OrganizationID
	}
	return target.OwnerID
}

func fineGrainedSelectorMatches(actor Principal, target AuthorizationTarget) bool {
	credential := actor.TokenAuthorization
	switch credential.Selector {
	case "all_user_repositories":
		return target.OrganizationID == "" && target.OwnerID == actor.UserID
	case "selected_repositories":
		return target.RepositoryID != "" && slices.ContainsFunc(credential.Permissions, func(grant TokenRepositoryPermission) bool {
			return grant.RepositoryID == target.RepositoryID
		})
	case "owner":
		return credential.SelectorOwnerID != "" && credential.SelectorOwnerID == targetOwner(target)
	default:
		return false
	}
}

func classicScopeLevel(scopes []string, target AuthorizationTarget, resource string) Level {
	switch resource {
	case permission.Organization:
		switch {
		case slices.Contains(scopes, identity.ScopeAdminOrg):
			return LevelOwner
		case slices.Contains(scopes, identity.ScopeWriteOrg):
			return LevelWrite
		case slices.Contains(scopes, identity.ScopeReadOrg):
			return LevelRead
		}
	case permission.Packages:
		switch {
		case slices.Contains(scopes, identity.ScopePackages), slices.Contains(scopes, identity.ScopeWritePackages):
			return LevelWrite
		case slices.Contains(scopes, identity.ScopeReadPackages):
			return LevelRead
		}
	case permission.Actions:
		if slices.Contains(scopes, identity.ScopeWorkflow) {
			return LevelWrite
		}
		if slices.Contains(scopes, identity.ScopeRepo) {
			return LevelRead
		}
	default:
		if slices.Contains(scopes, identity.ScopeRepo) {
			return LevelOwner
		}
		if target.Visibility == VisibilityPublic {
			if slices.Contains(scopes, identity.ScopePublicRepo) {
				return LevelWrite
			}
			return LevelRead
		}
	}
	return LevelNone
}

func tokenPermissionLevel(level string) Level {
	switch level {
	case "admin":
		return LevelAdmin
	case "write":
		return LevelWrite
	case "read":
		return LevelRead
	default:
		return LevelNone
	}
}

func repositoryTarget(repo Repository) AuthorizationTarget {
	return AuthorizationTarget{RepositoryID: repo.ID, OwnerID: repo.OwnerID, OrganizationID: repo.OrganizationID,
		Visibility: repo.Visibility, Archived: repo.Archived}
}

func (s *Service) Decide(ctx context.Context, actor Principal, repo Repository, resource string, required Level) (Decision, error) {
	return s.decideResource(ctx, actor, repo, resource, required, required)
}

// userMinimum expresses a domain rule such as allowing authenticated readers
// to open an issue. The credential still needs write access to the resource.
func (s *Service) decideResource(ctx context.Context, actor Principal, repo Repository, resource string, required, userMinimum Level) (Decision, error) {
	var base Level
	if actor.Kind != KindAppInstallation && actor.Kind != KindDeployKey {
		var err error
		base, err = s.levelForSeen(ctx, actor, repo, map[string]bool{})
		if err != nil {
			return Decision{}, err
		}
		if actor.UserID != "" && base.Allows(userMinimum) {
			base = max(base, required)
		}
	}
	return Authorize(actor, repositoryTarget(repo), resource, required, base), nil
}

// ResourceAccess is the named-permission extension of repository access.
type ResourceAccess interface {
	RequireResource(context.Context, Principal, string, string, Level, Level) (Repository, Level, error)
}

// RequireResource enforces a named repository permission for a domain service.
func (s *Service) RequireResource(ctx context.Context, actor Principal, repoID, resource string, required, userMinimum Level) (Repository, Level, error) {
	found, err := s.store.FindByID(ctx, repoID)
	if err != nil {
		return Repository{}, LevelNone, err
	}
	return s.requireResource(ctx, actor, found, resource, required, userMinimum)
}

func (s *Service) ResolveResource(ctx context.Context, actor Principal, ownerID, name string, organization bool, resource string) (Repository, Level, error) {
	var found Repository
	var err error
	if organization {
		store, ok := s.store.(OrganizationStore)
		if !ok {
			return Repository{}, LevelNone, ErrNotFound
		}
		found, err = store.FindByOrganizationAndFoldedName(ctx, ownerID, FoldName(name))
	} else {
		found, err = s.store.FindByOwnerAndFoldedName(ctx, ownerID, FoldName(name))
	}
	if err != nil {
		return Repository{}, LevelNone, err
	}
	return s.requireResource(ctx, actor, found, resource, LevelRead, LevelRead)
}

func (s *Service) requireResource(ctx context.Context, actor Principal, found Repository, resource string, required, userMinimum Level) (Repository, Level, error) {
	decision, err := s.decideResource(ctx, actor, found, resource, max(required, LevelRead), max(userMinimum, LevelRead))
	if err != nil {
		return Repository{}, LevelNone, err
	}
	switch {
	case decision.Allowed:
		return found, decision.Level, nil
	case decision.Reason == ReasonArchived:
		return Repository{}, decision.Level, ErrArchived
	case decision.Level < LevelRead:
		return Repository{}, LevelNone, ErrNotFound
	default:
		return Repository{}, decision.Level, ErrForbidden
	}
}

// ListInstallationRepositories returns the selected repository metadata even
// when the installation has no contents permission.
func (s *Service) ListInstallationRepositories(ctx context.Context, actor Principal, limit, offset int) (Page, error) {
	if actor.installation == nil {
		return Page{}, ErrForbidden
	}
	if limit < 1 || limit > MaxListLimit {
		limit = DefaultListLimit
	}
	query := ListQuery{Viewer: actor, Limit: len(actor.installation.RepositoryIDs)}
	if query.Limit == 0 {
		return Page{Repositories: []Repository{}}, nil
	}
	candidates, err := s.store.ListVisible(ctx, query)
	if err != nil {
		return Page{}, err
	}
	visible := make([]Repository, 0, len(candidates))
	for _, candidate := range candidates {
		decision, err := s.Decide(ctx, actor, candidate, permission.Metadata, LevelRead)
		if err != nil {
			return Page{}, err
		}
		if decision.Allowed {
			visible = append(visible, candidate)
		}
	}
	total := len(visible)
	offset = min(max(offset, 0), total)
	end := min(offset+limit, total)
	return Page{Repositories: visible[offset:end], Total: total, HasMore: end < total}, nil
}

// SQL supplies candidate grants. The credential decision runs before a row
// advances the caller's offset or fills its page.
func (s *Service) listAuthorized(ctx context.Context, query ListQuery, resource string) (Page, error) {
	limit, skip := query.Limit-1, query.Offset
	query.Offset, query.Limit = 0, MaxListLimit
	page := Page{Repositories: []Repository{}}
	for {
		candidates, err := s.store.ListVisible(ctx, query)
		if err != nil {
			return Page{}, err
		}
		for _, candidate := range candidates {
			decision, err := s.Decide(ctx, query.Viewer, candidate, resource, LevelRead)
			if err != nil {
				return Page{}, err
			}
			if !decision.Allowed {
				continue
			}
			if skip > 0 {
				skip--
				continue
			}
			if len(page.Repositories) == limit {
				page.HasMore = true
				return page, nil
			}
			page.Repositories = append(page.Repositories, candidate)
		}
		if len(candidates) < query.Limit {
			return page, nil
		}
		query.Offset += len(candidates)
	}
}
