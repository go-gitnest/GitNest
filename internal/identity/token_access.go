package identity

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/google/uuid"
)

// Personal access tokens.

// TokenKind identifies the two PAT models exposed by the API.
type TokenKind string

const (
	TokenKindClassic     TokenKind = "classic"
	TokenKindFineGrained TokenKind = "fine_grained"
	// These credential kinds are emitted by the OAuth and GitHub App
	// resolvers. They are not accepted by PAT creation, but share the token
	// authentication seam used by API and Git transports.
	TokenKindOAuth TokenKind = "oauth"
	// Short aliases keep the domain pleasant for callers that already use
	// Kind-prefixed enums elsewhere in identity.
	KindClassic     = TokenKindClassic
	KindFineGrained = TokenKindFineGrained
)

// FineGrainedSelector identifies the repositories a fine-grained token can reach.
type FineGrainedSelector string

const (
	SelectorAllUserRepositories       FineGrainedSelector = "all_user_repositories"
	SelectorSelectedRepositories      FineGrainedSelector = "selected_repositories"
	SelectorOwner                     FineGrainedSelector = "owner"
	SelectorAllUserRepos                                  = SelectorAllUserRepositories
	SelectorSelectedRepos                                 = SelectorSelectedRepositories
	TokenSelectorAllUserRepositories                      = SelectorAllUserRepositories
	TokenSelectorSelectedRepositories                     = SelectorSelectedRepositories
	TokenSelectorOwner                                    = SelectorOwner
)

// FineGrainedPermission is one resource-level grant. RepositoryID is set for a
// selected repository, and OwnerID is set for an owner selector or an
// owner-scoped permission.
type FineGrainedPermission struct {
	Resource     string
	Level        string
	RepositoryID string
	OwnerID      string
}

// TokenPermission is a short compatibility name for a fine-grained grant.
type TokenPermission = FineGrainedPermission

// FineGrainedTokenPermission is an explicit name for callers that prefer the
// token domain terminology.
type FineGrainedTokenPermission = FineGrainedPermission

// TokenCredential is the non-secret authorization material attached to a user
// after token authentication. It is deliberately separate from Token so a
// listing cannot accidentally expose credential metadata that is not needed by
// a response.
type TokenCredential struct {
	Kind            TokenKind
	Scopes          []string
	Selector        FineGrainedSelector
	SelectorOwnerID string
	Permissions     []FineGrainedPermission
}

// Classic PAT scopes accepted by GitHub-compatible clients. The repository
// service currently consumes repo/public_repo for repository access. Keeping
// the complete fixed registry here lets creation reject typos while later
// services can add enforcement without changing the token storage contract.
const (
	ScopeRepo             = "repo"
	ScopeRepoStatus       = "repo:status"
	ScopeRepoDeployment   = "repo_deployment"
	ScopePublicRepo       = "public_repo"
	ScopeRepoInvite       = "repo:invite"
	ScopeSecurityEvents   = "security_events"
	ScopeAdminRepoHook    = "admin:repo_hook"
	ScopeWriteRepoHook    = "write:repo_hook"
	ScopeReadRepoHook     = "read:repo_hook"
	ScopeAdminOrg         = "admin:org"
	ScopeWriteOrg         = "write:org"
	ScopeReadOrg          = "read:org"
	ScopeManageRunnersOrg = "manage_runners:org"
	ScopeSelfRunner       = "self:runner"
	ScopeWorkflow         = "workflow"
	ScopeUser             = "user"
	ScopeReadUser         = "read:user"
	ScopeUserEmail        = "user:email"
	ScopeUserFollow       = "user:follow"
	ScopeDeleteRepo       = "delete_repo"
	ScopeWriteDiscussion  = "write:discussion"
	ScopeReadDiscussion   = "read:discussion"
	ScopeAdminPublicKey   = "admin:public_key"
	ScopeWritePublicKey   = "write:public_key"
	ScopeReadPublicKey    = "read:public_key"
	ScopeAdminGPGKey      = "admin:gpg_key"
	ScopeWriteGPGKey      = "write:gpg_key"
	ScopeReadGPGKey       = "read:gpg_key"
	ScopeNotifications    = "notifications"
	ScopeGist             = "gist"
	ScopeCodespace        = "codespace"
	ScopeCopilot          = "copilot"
	ScopePackages         = "packages"
	ScopeReadPackages     = "read:packages"
	ScopeWritePackages    = "write:packages"
	ScopeDeletePackages   = "delete:packages"
)

// ScopeSet is every scope this build accepts, in the order a message should list them.
//
// It is a list rather than a map so a refusal can name the accepted values in a stable
// order, which is what makes the message testable.
var ScopeSet = []string{
	ScopeRepo, ScopeRepoStatus, ScopeRepoDeployment, ScopePublicRepo,
	ScopeRepoInvite, ScopeSecurityEvents, ScopeAdminRepoHook, ScopeWriteRepoHook,
	ScopeReadRepoHook, ScopeAdminOrg, ScopeWriteOrg, ScopeReadOrg,
	ScopeManageRunnersOrg, ScopeSelfRunner, ScopeWorkflow, ScopeUser, ScopeReadUser,
	ScopeUserEmail, ScopeUserFollow, ScopeDeleteRepo, ScopeWriteDiscussion,
	ScopeReadDiscussion, ScopeAdminPublicKey, ScopeWritePublicKey, ScopeReadPublicKey,
	ScopeAdminGPGKey, ScopeWriteGPGKey, ScopeReadGPGKey, ScopeNotifications,
	ScopeGist, ScopeCodespace, ScopeCopilot, ScopePackages, ScopeReadPackages,
	ScopeWritePackages, ScopeDeletePackages,
}

// Token length bounds.
//
// A token is 32 random bytes in unpadded base64url, so exactly 43 characters. The bounds
// exist for validation rather than for the generator: a presented value outside them
// cannot be a token this build issued, so it is refused before a database round trip.
const (
	MinTokenLength = 43
	MaxTokenLength = 43
	// tokenPrefixLength is how much of a token is stored in the clear for a listing and
	// for the administrator revoke command.
	//
	// Twelve characters is enough to distinguish two tokens by eye and far too little to
	// be a credential: the remaining thirty-one characters carry the entropy, and the
	// digest is what authenticates. `administration.md` requires a revoke "by its display
	// prefix", and a shorter prefix would collide between two tokens issued seconds
	// apart.
	tokenPrefixLength = 12
	// MaxTokenNameLength bounds the label an owner gives a token.
	MaxTokenNameLength = 100
)

// Token is a personal access token, as anything outside this package sees it.
//
// The digest is absent by design, on the same reasoning as User's password material:
// this type travels to transports and into responses, and a stored digest must not
// travel with it.
type Token struct {
	ID              string
	UserID          string
	Name            string
	Prefix          string
	Kind            TokenKind
	Scopes          []string
	Selector        FineGrainedSelector
	SelectorOwnerID string
	Permissions     []FineGrainedPermission
	CreatedAt       time.Time
	ExpiresAt       *time.Time
	// LastUsedAt is nil until W4.8 records a use.
	LastUsedAt *time.Time
	// RevokedAt is nil while the token works.
	RevokedAt *time.Time
}

// Revoked reports whether the token no longer authenticates.
func (t Token) Revoked() bool { return t.RevokedAt != nil }

// HasScope reports whether the token carries a scope.
func (t Token) HasScope(scope string) bool {
	for _, granted := range t.Scopes {
		if granted == scope {
			return true
		}
	}
	return false
}

// NewTokenInput is a request to create a token.
type NewTokenInput struct {
	UserID              string
	Name                string
	Scopes              []string
	Kind                TokenKind
	TokenKind           TokenKind
	ExpiresAt           *time.Time
	Selector            FineGrainedSelector
	SelectorType        FineGrainedSelector
	SelectorOwnerID     string
	Permissions         []FineGrainedPermission
	ResourcePermissions []FineGrainedPermission
}

// ValidateNormalized checks a creation request and returns it normalized.
//
// Normalization is trimming the name and de-duplicating the scopes, so a request that
// says `["repo", "repo"]` stores one scope rather than a set that compares unequal to an
// identical grant.
func (i NewTokenInput) ValidateNormalized() (NewTokenInput, error) {
	kind := i.Kind
	if kind == "" {
		kind = i.TokenKind
	}
	selector := i.Selector
	if selector == "" {
		selector = i.SelectorType
	}
	permissionsInput := i.Permissions
	if len(permissionsInput) == 0 {
		permissionsInput = i.ResourcePermissions
	}
	normalized := NewTokenInput{
		UserID: i.UserID, Name: strings.TrimSpace(i.Name), Kind: kind,
		ExpiresAt: i.ExpiresAt, Selector: selector,
		SelectorOwnerID: strings.TrimSpace(i.SelectorOwnerID),
	}
	legacyClassic := normalized.Kind == ""
	if normalized.Kind == "" {
		normalized.Kind = TokenKindClassic
	}
	if normalized.Kind == TokenKind("fine-grained") {
		normalized.Kind = TokenKindFineGrained
	}
	if normalized.Kind != TokenKindClassic && normalized.Kind != TokenKindFineGrained {
		return NewTokenInput{}, fmt.Errorf("the token kind %q is not supported", normalized.Kind)
	}

	if normalized.Name == "" {
		return NewTokenInput{}, errors.New("a token needs a name")
	}
	if len(normalized.Name) > MaxTokenNameLength {
		return NewTokenInput{}, fmt.Errorf("a token name is at most %d characters", MaxTokenNameLength)
	}
	if i.UserID == "" {
		return NewTokenInput{}, errors.New("a token needs an account")
	}

	// An unknown scope is refused rather than dropped. Dropping it would issue a token
	// with fewer permissions than the caller asked for and no indication that the request
	// was partly ignored, which is the failure mode where a client believes it holds an
	// access it does not.
	seen := map[string]bool{}
	for _, raw := range i.Scopes {
		scope := strings.TrimSpace(raw)
		if scope == "" {
			continue
		}
		if !validScope(scope) {
			return NewTokenInput{}, fmt.Errorf("the scope %q is not one this server grants; accepted scopes are %s",
				scope, strings.Join(ScopeSet, ", "))
		}
		// Calls made through the phase-1 service contract omitted Kind and
		// were explicitly limited to repo. The API and W4.8 callers name the
		// classic kind and receive the complete fixed registry above.
		if legacyClassic && scope != ScopeRepo {
			return NewTokenInput{}, fmt.Errorf("the scope %q is not one this server grants; accepted scopes are %s",
				scope, ScopeRepo)
		}
		if seen[scope] {
			continue
		}
		seen[scope] = true
		normalized.Scopes = append(normalized.Scopes, scope)
	}
	if normalized.Kind == TokenKindClassic && len(normalized.Scopes) == 0 {
		// A token with no scope would authenticate a caller and grant it nothing, which is
		// indistinguishable from a broken token. Defaulting to `repo` is what a client
		// asking for "a token" means.
		normalized.Scopes = []string{ScopeRepo}
	}
	if normalized.Kind == TokenKindFineGrained {
		if len(normalized.Scopes) != 0 {
			return NewTokenInput{}, errors.New("fine-grained tokens cannot carry classic scopes")
		}
		normalized.Scopes = []string{}
		if normalized.Selector == FineGrainedSelector("all") {
			normalized.Selector = SelectorAllUserRepositories
		}
		if normalized.Selector == FineGrainedSelector("selected") {
			normalized.Selector = SelectorSelectedRepositories
		}
		if normalized.Selector != SelectorAllUserRepositories && normalized.Selector != SelectorSelectedRepositories && normalized.Selector != SelectorOwner {
			return NewTokenInput{}, errors.New("a fine-grained token needs a valid repository selector")
		}
		if normalized.Selector == SelectorOwner && normalized.SelectorOwnerID == "" {
			return NewTokenInput{}, errors.New("an owner selector needs an owner")
		}
		if normalized.Selector == SelectorSelectedRepositories && len(permissionsInput) == 0 {
			return NewTokenInput{}, errors.New("a selected-repository token needs at least one repository permission")
		}
		permissions := make([]FineGrainedPermission, 0, len(permissionsInput))
		seenPermissions := map[string]bool{}
		for _, permission := range permissionsInput {
			permission.Resource = strings.TrimSpace(permission.Resource)
			permission.Level = strings.TrimSpace(permission.Level)
			permission.RepositoryID = strings.TrimSpace(permission.RepositoryID)
			permission.OwnerID = strings.TrimSpace(permission.OwnerID)
			if permission.Resource == "" || (permission.Level != "read" && permission.Level != "write" && permission.Level != "admin") {
				return NewTokenInput{}, errors.New("a fine-grained permission needs a resource and read, write, or admin level")
			}
			if normalized.Selector == SelectorSelectedRepositories && permission.RepositoryID == "" {
				return NewTokenInput{}, errors.New("selected-repository permissions need a repository")
			}
			if normalized.Selector == SelectorOwner && permission.OwnerID == "" {
				permission.OwnerID = normalized.SelectorOwnerID
			}
			key := permission.Resource + "\x00" + permission.Level + "\x00" + permission.RepositoryID + "\x00" + permission.OwnerID
			if !seenPermissions[key] {
				seenPermissions[key] = true
				permissions = append(permissions, permission)
			}
		}
		if normalized.Selector == SelectorAllUserRepositories && len(permissions) == 0 {
			permissions = append(permissions, FineGrainedPermission{Resource: "contents", Level: "read"})
		}
		normalized.Permissions = permissions
	} else {
		// Classic credentials use only scope strings. Discarding fine-grained
		// selector fields here keeps the persisted row internally consistent
		// even when a client sends fields meant for the other token kind.
		normalized.Selector = ""
		normalized.SelectorOwnerID = ""
		normalized.Permissions = nil
	}
	// The order is fixed rather than the order the caller supplied, so a listing reads
	// the same way regardless of how it was requested.
	sortScopes(normalized.Scopes)
	normalized.TokenKind = normalized.Kind
	normalized.SelectorType = normalized.Selector
	normalized.ResourcePermissions = append([]FineGrainedPermission(nil), normalized.Permissions...)
	return normalized, nil
}

// validScope reports whether a scope is one this build enforces.
func validScope(scope string) bool {
	for _, accepted := range ScopeSet {
		if scope == accepted {
			return true
		}
	}
	return false
}

// sortScopes orders a scope set against ScopeSet, so the stored value is stable.
func sortScopes(scopes []string) {
	for i := 1; i < len(scopes); i++ {
		for j := i; j > 0 && scopeRank(scopes[j]) < scopeRank(scopes[j-1]); j-- {
			scopes[j], scopes[j-1] = scopes[j-1], scopes[j]
		}
	}
}

// scopeRank is a scope's position in the accepted set, with unknown values last.
func scopeRank(scope string) int {
	for i, accepted := range ScopeSet {
		if scope == accepted {
			return i
		}
	}
	return len(ScopeSet)
}

// NewTokenRecord is what the store persists for a new token.
//
// It carries the digest and the prefix, and never the token itself: the raw value is
// returned to the caller once and is not part of anything stored.
type NewTokenRecord struct {
	ID                    string
	UserID                string
	Name                  string
	TokenPrefix           string
	TokenHash             []byte
	Scopes                []string
	Kind                  TokenKind
	ExpiresAt             *time.Time
	Selector              FineGrainedSelector
	SelectorOwnerID       string
	Permissions           []FineGrainedPermission
	MachineOrganizationID string
	Audit                 *audit.Event
}

// PrefixOf returns the display prefix of a token.
//
// It is exported because the administrator revoke command resolves a prefix the operator
// typed, and both sides must agree on how much of a token is stored in the clear.
func PrefixOf(token string) string {
	if len(token) <= tokenPrefixLength {
		return token
	}
	return token[:tokenPrefixLength]
}

// ValidateTokenShape reports whether a presented value could be a token this build
// issued.
//
// It is a shape check, not an authentication: a value of the wrong length cannot have
// come from the generator, so refusing it here avoids a database round trip on every
// malformed request. What authenticates is the digest comparison the store performs.
func ValidateTokenShape(value string) error {
	if value == "" {
		return ErrInvalidToken
	}
	if len(value) < MinTokenLength || len(value) > MaxTokenLength {
		return fmt.Errorf("%w: its length is not that of an issued token", ErrInvalidToken)
	}
	// Base64url without padding, which is what NewToken emits. Checking the alphabet here
	// means a value containing a character the encoding cannot produce — a space from a
	// copy-paste, a newline from a header — is refused as malformed rather than merely
	// not found.
	for i := 0; i < len(value); i++ {
		c := value[i]
		isUpper := c >= 'A' && c <= 'Z'
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isUpper && !isLower && !isDigit && c != '-' && c != '_' {
			return fmt.Errorf("%w: it contains a character the token encoding cannot produce", ErrInvalidToken)
		}
	}
	return nil
}

// newTokenIdentifier returns an identifier for a token row.
func newTokenIdentifier() string {
	// UUIDv7 rather than v4: it is time-ordered, so an index over it stays compact as rows
	// accumulate, and a token list is naturally ordered by creation.
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}
