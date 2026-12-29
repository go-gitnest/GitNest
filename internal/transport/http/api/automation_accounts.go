package api

import (
	"errors"
	"net/http"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/permission"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type deployKeyResponse struct {
	sshKeyResponse
	ReadOnly bool `json:"read_only"`
}

func deployKeyView(key repository.DeployKey) deployKeyResponse {
	return deployKeyResponse{sshKeyResponse: sshKeyResponse{
		ID: key.ID, Title: key.Title, Key: key.PublicKey, Type: key.Type, Fingerprint: key.Fingerprint,
		CreatedAt: key.CreatedAt.UTC(), LastUsedAt: key.LastUsedAt, RevokedAt: key.RevokedAt,
	}, ReadOnly: key.ReadOnly}
}

func RegisterDeployKeys(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup, repos RepositoryService, keys *repository.DeployKeyService) {
	const base = "/api/v1/repos/{owner}/{repo}/keys"
	route := func(method, suffix string, handler func(http.ResponseWriter, *http.Request, repository.Principal, string)) {
		mux.HandleFunc(method+" "+base+suffix, func(w http.ResponseWriter, r *http.Request) {
			user, digest, ok := requireSession(w, r, accounts)
			if !ok || (method != http.MethodGet && !requireCSRF(w, r, digest)) {
				return
			}
			actor := principalFor(user)
			repo, _, _, ok := resolveRepositoryFor(w, r, owners, repos, actor, repository.LevelRead, permission.Administration)
			if ok {
				handler(w, r, actor, repo.ID)
			}
		})
	}
	route(http.MethodGet, "", func(w http.ResponseWriter, r *http.Request, actor repository.Principal, repoID string) {
		items, err := keys.List(r.Context(), actor, repoID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		page, err := ParsePageOptions(r.URL.Query())
		if err != nil {
			WriteValidationError(w, "deploy_key", "page", "invalid", err.Error())
			return
		}
		result := Paginate(items, page)
		views := make([]deployKeyResponse, 0, len(result.Items))
		for _, key := range result.Items {
			views = append(views, deployKeyView(key))
		}
		SetPaginationHeaders(w, r, page, result.Total)
		writeJSON(w, http.StatusOK, views)
	})
	route(http.MethodPost, "", func(w http.ResponseWriter, r *http.Request, actor repository.Principal, repoID string) {
		var input struct {
			Title    string `json:"title"`
			Key      string `json:"key"`
			ReadOnly *bool  `json:"read_only"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		key, err := keys.Register(r.Context(), actor, repoID, input.Title, input.Key,
			input.ReadOnly == nil || *input.ReadOnly, requestContextFor(r))
		if err != nil {
			writeSSHKeyError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, deployKeyView(key))
	})
	route(http.MethodDelete, "/{key}", func(w http.ResponseWriter, r *http.Request, actor repository.Principal, repoID string) {
		err := keys.Revoke(r.Context(), actor, repoID, r.PathValue("key"), requestContextFor(r))
		if errors.Is(err, repository.ErrDeployKeyNotFound) {
			writeAPINotFound(w)
			return
		}
		if err != nil {
			writeDomainError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

type machineUserResponse struct {
	Login     string       `json:"login"`
	ID        string       `json:"id"`
	Type      string       `json:"type"`
	Status    string       `json:"status"`
	CreatedAt APITimestamp `json:"created_at"`
}

func machineUserView(user identity.User) machineUserResponse {
	return machineUserResponse{Login: user.Username, ID: user.ID, Type: "MachineUser", Status: string(user.Status), CreatedAt: NewAPITimestamp(user.CreatedAt)}
}

func RegisterMachineUsers(mux *http.ServeMux, accounts AccountService, orgs *organizations.Service, machines *organizations.MachineUserService) {
	const base = "/api/v1/orgs/{org}/machine-users"
	route := func(method, suffix string, handler func(http.ResponseWriter, *http.Request, repository.Principal, string)) {
		mux.HandleFunc(method+" "+base+suffix, func(w http.ResponseWriter, r *http.Request) {
			user, digest, ok := requireSession(w, r, accounts)
			if !ok || (method != http.MethodGet && !requireCSRF(w, r, digest)) {
				return
			}
			actor := principalFor(user)
			org, err := orgs.Get(r.Context(), actor, r.PathValue("org"))
			if err != nil {
				writeDomainError(w, err)
				return
			}
			handler(w, r, actor, org.ID)
		})
	}
	route(http.MethodPost, "", func(w http.ResponseWriter, r *http.Request, actor repository.Principal, orgID string) {
		var input struct {
			Login string `json:"login"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		user, err := machines.Create(r.Context(), actor, orgID, input.Login, requestContextFor(r))
		if err != nil {
			writeMachineError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, machineUserView(user))
	})
	route(http.MethodGet, "", func(w http.ResponseWriter, r *http.Request, actor repository.Principal, orgID string) {
		items, err := machines.List(r.Context(), actor, orgID)
		if err != nil {
			writeMachineError(w, err)
			return
		}
		page, err := ParsePageOptions(r.URL.Query())
		if err != nil {
			WriteValidationError(w, "machine_user", "page", "invalid", err.Error())
			return
		}
		result := Paginate(items, page)
		views := make([]machineUserResponse, 0, len(result.Items))
		for _, user := range result.Items {
			views = append(views, machineUserView(user))
		}
		SetPaginationHeaders(w, r, page, result.Total)
		writeJSON(w, http.StatusOK, views)
	})
	route(http.MethodDelete, "/{login}", func(w http.ResponseWriter, r *http.Request, actor repository.Principal, orgID string) {
		if err := machines.Revoke(r.Context(), actor, orgID, r.PathValue("login"), requestContextFor(r)); err != nil {
			writeMachineError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	route(http.MethodPost, "/{login}/tokens", func(w http.ResponseWriter, r *http.Request, actor repository.Principal, orgID string) {
		var body tokenRequest
		if !decodeJSON(w, r, &body) {
			return
		}
		in, err := tokenInput("", body)
		if err != nil {
			WriteValidationError(w, "access_token_metadata", "", "invalid", err.Error())
			return
		}
		created, err := machines.CreateToken(r.Context(), actor, orgID, r.PathValue("login"), in, requestContextFor(r))
		if err != nil {
			writeMachineError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, tokenResponse(created.Token, created.Value))
	})
	route(http.MethodGet, "/{login}/tokens", func(w http.ResponseWriter, r *http.Request, actor repository.Principal, orgID string) {
		items, err := machines.ListTokens(r.Context(), actor, orgID, r.PathValue("login"))
		if err != nil {
			writeMachineError(w, err)
			return
		}
		page, err := ParsePageOptions(r.URL.Query())
		if err != nil {
			WriteValidationError(w, "access_token_metadata", "page", "invalid", err.Error())
			return
		}
		result := Paginate(items, page)
		views := make([]AccessTokenMetadataResponse, 0, len(result.Items))
		for _, token := range result.Items {
			views = append(views, tokenMetadata(token))
		}
		SetPaginationHeaders(w, r, page, result.Total)
		writeJSON(w, http.StatusOK, views)
	})
	route(http.MethodDelete, "/{login}/tokens/{token}", func(w http.ResponseWriter, r *http.Request, actor repository.Principal, orgID string) {
		err := machines.RevokeToken(r.Context(), actor, orgID, r.PathValue("login"), r.PathValue("token"), requestContextFor(r))
		if errors.Is(err, identity.ErrInvalidToken) {
			writeAPINotFound(w)
			return
		}
		if err != nil {
			writeMachineError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func writeMachineError(w http.ResponseWriter, err error) {
	if errors.Is(err, organizations.ErrMachineUserNotFound) {
		writeAPINotFound(w)
		return
	}
	writeDomainError(w, err)
}
