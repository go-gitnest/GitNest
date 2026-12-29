package api

import (
	"errors"
	"net/http"

	"github.com/go-gitnest/GitNest/internal/actions"
	"github.com/go-gitnest/GitNest/internal/permission"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// RegisterActionSecrets mounts the write-only repository secret and variable
// management surface. Secret values are accepted on writes and are never part
// of a response. Resolution for a running job stays inside actions services.
func RegisterActionSecrets(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup, repositories RepositoryService, service *actions.SecretService) {
	if service == nil {
		return
	}
	resolve := func(w http.ResponseWriter, r *http.Request) (actions.SecretTarget, repository.Principal, bool) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead && authorizationToken(r) == "" {
			if _, err := r.Cookie(SessionCookie); err == nil && !csrfFromSession(w, r, accounts) {
				return actions.SecretTarget{}, repository.Principal{}, false
			}
		}
		actor, ok := resourcePrincipal(w, r, accounts)
		if !ok {
			return actions.SecretTarget{}, repository.Principal{}, false
		}
		row, _, _, ok := resolveRepositoryFor(w, r, owners, repositories, actor, repository.LevelRead, permission.Actions)
		return actions.SecretTarget{RepositoryID: row.ID}, actor, ok
	}
	mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/actions/secrets", func(w http.ResponseWriter, r *http.Request) {
		target, actor, ok := resolve(w, r)
		if !ok {
			return
		}
		items, err := service.ListSecrets(r.Context(), actor, target)
		if err != nil {
			writeActionSecretError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Secrets []actions.SecretMetadata `json:"secrets"`
		}{Secrets: items})
	})
	mux.HandleFunc("PUT /api/v1/repos/{owner}/{repo}/actions/secrets/{name}", func(w http.ResponseWriter, r *http.Request) {
		target, actor, ok := resolve(w, r)
		if !ok {
			return
		}
		var body struct {
			Value string `json:"value"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		metadata, err := service.PutSecret(r.Context(), actions.SecretInput{Actor: actor, SecretTarget: target, Name: r.PathValue("name"), Value: body.Value})
		if err != nil {
			writeActionSecretError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, metadata)
	})
	mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/actions/secrets", func(w http.ResponseWriter, r *http.Request) {
		target, actor, ok := resolve(w, r)
		if !ok {
			return
		}
		var body struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		metadata, err := service.PutSecret(r.Context(), actions.SecretInput{Actor: actor, SecretTarget: target, Name: body.Name, Value: body.Value})
		if err != nil {
			writeActionSecretError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, metadata)
	})
	mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/actions/variables", func(w http.ResponseWriter, r *http.Request) {
		target, actor, ok := resolve(w, r)
		if !ok {
			return
		}
		items, err := service.ListVariables(r.Context(), actor, target)
		if err != nil {
			writeActionSecretError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Variables []actions.VariableMetadata `json:"variables"`
		}{Variables: items})
	})
	mux.HandleFunc("PUT /api/v1/repos/{owner}/{repo}/actions/variables/{name}", func(w http.ResponseWriter, r *http.Request) {
		target, actor, ok := resolve(w, r)
		if !ok {
			return
		}
		var body struct {
			Value string `json:"value"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		metadata, err := service.PutVariable(r.Context(), actions.VariableInput{Actor: actor, SecretTarget: target, Name: r.PathValue("name"), Value: body.Value})
		if err != nil {
			writeActionSecretError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, metadata)
	})
}

func writeActionSecretError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, actions.ErrSecretForbidden), errors.Is(err, actions.ErrSecretNotFound):
		writeAPINotFound(w)
	case errors.Is(err, actions.ErrSecretInvalid), errors.Is(err, actions.ErrSecretKeyMissing), errors.Is(err, actions.ErrSecretKeyInvalid):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		writeDomainError(w, err)
	}
}
