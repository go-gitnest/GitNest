package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/identity"
)

// TokenManagementService is the shared PAT use-case surface. The API does not
// inspect hashes, scopes, or selectors. It delegates creation, validation, and
// revocation to identity.Service.
type TokenManagementService interface {
	CreateToken(context.Context, identity.CreateTokenInput) (identity.CreatedToken, error)
	ListTokens(context.Context, string) ([]identity.Token, error)
	RevokeToken(context.Context, string, string) (bool, error)
}

type tokenRequest struct {
	Name                  string                       `json:"name"`
	Kind                  identity.TokenKind           `json:"kind"`
	TokenKind             identity.TokenKind           `json:"token_kind"`
	Scopes                []string                     `json:"scopes"`
	ExpiresAt             string                       `json:"expires_at"`
	RepositorySelection   identity.FineGrainedSelector `json:"repository_selection"`
	SelectedRepositoryIDs []string                     `json:"selected_repository_ids"`
	SelectorOwnerID       string                       `json:"selector_owner_id"`
	Selector              *tokenSelectorRequest        `json:"selector"`
	Permissions           []tokenPermissionRequest     `json:"permissions"`
}

type tokenSelectorRequest struct {
	Type          identity.FineGrainedSelector `json:"type"`
	OwnerID       string                       `json:"owner_id"`
	Repositories  []string                     `json:"repositories"`
	RepositoryIDs []string                     `json:"repository_ids"`
}

type tokenPermissionRequest struct {
	Resource     string `json:"resource"`
	Level        string `json:"level"`
	RepositoryID string `json:"repository_id"`
	OwnerID      string `json:"owner_id"`
}

type createdTokenResponse struct {
	ID                  string                          `json:"id"`
	Name                string                          `json:"name"`
	Kind                string                          `json:"kind"`
	Prefix              string                          `json:"prefix"`
	Scopes              []string                        `json:"scopes"`
	RepositorySelection string                          `json:"repository_selection,omitempty"`
	SelectorOwnerID     string                          `json:"selector_owner_id,omitempty"`
	Permissions         []AccessTokenPermissionResponse `json:"permissions,omitempty"`
	Token               string                          `json:"token"`
	CreatedAt           APITimestamp                    `json:"created_at"`
	ExpiresAt           *APITimestamp                   `json:"expires_at"`
	LastUsedAt          *APITimestamp                   `json:"last_used_at"`
	RevokedAt           *APITimestamp                   `json:"revoked_at"`
}

// RegisterTokens exposes PAT creation, metadata listing, and revocation. Both
// the browser session and a PAT in Bearer/token Authorization can authenticate
// these routes. A browser mutation still requires CSRF, while a PAT is already
// a non-cookie credential and does not.
func RegisterTokens(mux *http.ServeMux, accounts AccountService, tokens TokenManagementService) {
	if mux == nil || accounts == nil || tokens == nil {
		return
	}
	register := func(method, suffix string, handler http.HandlerFunc) {
		mux.HandleFunc(method+" /api/v1/user/tokens"+suffix, handler)
		mux.HandleFunc(method+" /api/v1/user/personal-access-tokens"+suffix, handler)
		mux.HandleFunc(method+" /api/v1/user/personal_access_tokens"+suffix, handler)
	}

	register(http.MethodPost, "", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Authorization")
		user, csrf, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, csrf) {
			return
		}
		var body tokenRequest
		if !decodeJSON(w, r, &body) {
			return
		}
		input, err := tokenInput(user.ID, body)
		if err != nil {
			WriteValidationError(w, "personal_access_token", "", "invalid", err.Error())
			return
		}
		created, err := tokens.CreateToken(r.Context(), input)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, tokenResponse(created.Token, created.Value))
	})

	register(http.MethodGet, "", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Authorization")
		user, _, ok := requireSession(w, r, accounts)
		if !ok {
			return
		}
		items, err := tokens.ListTokens(r.Context(), user.ID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		options, err := ParsePageOptions(r.URL.Query())
		if err != nil {
			WriteValidationError(w, "personal_access_token", "page", "invalid", err.Error())
			return
		}
		page := Paginate(items, options)
		SetPaginationHeaders(w, r, options, page.Total)
		metadata := make([]AccessTokenMetadataResponse, 0, len(page.Items))
		for _, item := range page.Items {
			metadata = append(metadata, tokenMetadata(item))
		}
		writeJSON(w, http.StatusOK, metadata)
	})

	revoke := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Authorization")
		user, csrf, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, csrf) {
			return
		}
		tokenID := strings.TrimSpace(r.PathValue("token"))
		if tokenID == "" {
			WriteValidationError(w, "personal_access_token", "token", "required", "a token identifier is required")
			return
		}
		revoked, err := tokens.RevokeToken(r.Context(), user.ID, tokenID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if !revoked {
			writeAPINotFound(w)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	register(http.MethodDelete, "/{token}", revoke)
}

// RegisterPersonalAccessTokens is an explicit alias for callers that name the
// credential family rather than the short route name.
func RegisterPersonalAccessTokens(mux *http.ServeMux, accounts AccountService, tokens TokenManagementService) {
	RegisterTokens(mux, accounts, tokens)
}

func tokenInput(userID string, body tokenRequest) (identity.CreateTokenInput, error) {
	kind := body.Kind
	if kind == "" {
		kind = body.TokenKind
	}
	if kind == "" {
		kind = identity.TokenKindClassic
	}
	input := identity.CreateTokenInput{ActorID: userID, Name: body.Name, Kind: kind, Scopes: body.Scopes}
	if strings.TrimSpace(body.ExpiresAt) != "" {
		expires, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(body.ExpiresAt))
		if err != nil {
			return identity.CreateTokenInput{}, err
		}
		input.ExpiresAt = &expires
	}
	selector := body.Selector
	if selector == nil && (body.RepositorySelection != "" || len(body.SelectedRepositoryIDs) > 0 || body.SelectorOwnerID != "") {
		selector = &tokenSelectorRequest{
			Type: body.RepositorySelection, OwnerID: body.SelectorOwnerID,
			RepositoryIDs: body.SelectedRepositoryIDs,
		}
	}
	if selector != nil {
		input.Selector = selector.Type
		input.SelectorOwnerID = selector.OwnerID
		repositoryIDs := append([]string(nil), selector.Repositories...)
		repositoryIDs = append(repositoryIDs, selector.RepositoryIDs...)
		repositoryIDs = append(repositoryIDs, body.SelectedRepositoryIDs...)
		if len(repositoryIDs) > 0 {
			for _, repositoryID := range repositoryIDs {
				for _, permission := range body.Permissions {
					permission.RepositoryID = strings.TrimSpace(permission.RepositoryID)
					if permission.RepositoryID != "" && permission.RepositoryID != strings.TrimSpace(repositoryID) {
						continue
					}
					if permission.RepositoryID == "" {
						permission.RepositoryID = strings.TrimSpace(repositoryID)
					}
					input.Permissions = append(input.Permissions, identity.FineGrainedPermission{
						Resource: permission.Resource, Level: permission.Level,
						RepositoryID: permission.RepositoryID, OwnerID: permission.OwnerID,
					})
				}
			}
		} else {
			for _, permission := range body.Permissions {
				input.Permissions = append(input.Permissions, identity.FineGrainedPermission{
					Resource: permission.Resource, Level: permission.Level,
					RepositoryID: permission.RepositoryID, OwnerID: permission.OwnerID,
				})
			}
		}
	}
	if len(input.Permissions) == 0 {
		for _, permission := range body.Permissions {
			input.Permissions = append(input.Permissions, identity.FineGrainedPermission{
				Resource: permission.Resource, Level: permission.Level,
				RepositoryID: permission.RepositoryID, OwnerID: permission.OwnerID,
			})
		}
	}
	return input, nil
}

func tokenMetadata(token identity.Token) AccessTokenMetadataResponse {
	return AccessTokenMetadataResponse{
		ID: token.ID, Name: token.Name, Prefix: token.Prefix,
		Kind: string(token.Kind), Scopes: append([]string(nil), token.Scopes...),
		RepositorySelection: string(token.Selector), SelectorOwnerID: token.SelectorOwnerID,
		Permissions: permissionResponses(token.Permissions), CreatedAt: NewAPITimestamp(token.CreatedAt),
		ExpiresAt: timestampPointer(token.ExpiresAt), LastUsedAt: timestampPointer(token.LastUsedAt),
		RevokedAt: timestampPointer(token.RevokedAt),
	}
}

func tokenResponse(token identity.Token, value string) createdTokenResponse {
	metadata := tokenMetadata(token)
	return createdTokenResponse{
		ID: metadata.ID, Name: metadata.Name, Kind: metadata.Kind, Prefix: metadata.Prefix,
		Scopes: metadata.Scopes, RepositorySelection: metadata.RepositorySelection,
		SelectorOwnerID: metadata.SelectorOwnerID, Permissions: metadata.Permissions,
		Token: value, CreatedAt: metadata.CreatedAt, ExpiresAt: metadata.ExpiresAt,
		LastUsedAt: metadata.LastUsedAt, RevokedAt: metadata.RevokedAt,
	}
}

func permissionResponses(permissions []identity.FineGrainedPermission) []AccessTokenPermissionResponse {
	if len(permissions) == 0 {
		return nil
	}
	result := make([]AccessTokenPermissionResponse, 0, len(permissions))
	for _, permission := range permissions {
		result = append(result, AccessTokenPermissionResponse{
			Resource: permission.Resource, Level: permission.Level,
			RepositoryID: permission.RepositoryID, OwnerID: permission.OwnerID,
		})
	}
	return result
}

func timestampPointer(value *time.Time) *APITimestamp {
	if value == nil {
		return nil
	}
	converted := NewAPITimestamp(*value)
	return &converted
}
