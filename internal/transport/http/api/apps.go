package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type appRegistrationRequest struct {
	Slug         string            `json:"slug"`
	Name         string            `json:"name"`
	Description  string            `json:"description"`
	HomepageURL  string            `json:"homepage_url"`
	Organization string            `json:"organization"`
	Permissions  map[string]string `json:"permissions"`
}

type appAccountResponse struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

type githubAppResponse struct {
	ID          int64              `json:"id"`
	Slug        string             `json:"slug"`
	Name        string             `json:"name"`
	Description string             `json:"description"`
	ExternalURL string             `json:"external_url"`
	Owner       appAccountResponse `json:"owner"`
	ClientID    string             `json:"client_id"`
	Permissions map[string]string  `json:"permissions"`
	CreatedAt   APITimestamp       `json:"created_at"`
}

type createdGitHubAppResponse struct {
	App          githubAppResponse `json:"app"`
	ClientSecret string            `json:"client_secret"`
	PrivateKey   string            `json:"private_key"`
}

type githubInstallationResponse struct {
	ID                  int64              `json:"id"`
	AppID               int64              `json:"app_id"`
	Account             appAccountResponse `json:"account"`
	RepositorySelection string             `json:"repository_selection"`
	RepositoryNames     []string           `json:"repository_names,omitempty"`
	CreatedAt           APITimestamp       `json:"created_at"`
	SuspendedAt         *APITimestamp      `json:"suspended_at"`
}

type installationTokenResponse struct {
	Token       string            `json:"token"`
	ExpiresAt   APITimestamp      `json:"expires_at"`
	Permissions map[string]string `json:"permissions"`
}

type installationRepositoryService interface {
	ListInstallationRepositories(context.Context, repository.Principal, int, int) (repository.Page, error)
}

func RegisterGitHubApps(mux *http.ServeMux, accounts AccountService, apps *identity.AppService, repos installationRepositoryService) {
	mux.HandleFunc("POST /api/v1/apps", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireInteractiveSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		var body appRegistrationRequest
		if !decodeJSON(w, r, &body) {
			return
		}
		created, err := apps.Register(r.Context(), user, identity.GitHubAppRegistration{
			Slug: body.Slug, Name: body.Name, Description: body.Description, HomepageURL: body.HomepageURL,
			Organization: body.Organization, Permissions: body.Permissions,
		}, requestContextFor(r))
		if err != nil {
			writeApplicationError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, createdGitHubAppResponse{
			App: newGitHubAppResponse(created.App), ClientSecret: created.ClientSecret, PrivateKey: created.PrivateKey,
		})
	})
	mux.HandleFunc("GET /api/v1/apps/{app}", func(w http.ResponseWriter, r *http.Request) {
		app, err := apps.PublicApp(r.Context(), r.PathValue("app"))
		if err != nil {
			writeApplicationError(w, err)
			return
		}
		writeAPIJSON(w, http.StatusOK, true, newGitHubAppResponse(app))
	})
	mux.HandleFunc("POST /api/v1/apps/{app}/installations", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireInteractiveSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		var body struct {
			Organization string   `json:"organization"`
			Repositories []string `json:"repository_names"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		installed, err := apps.Install(r.Context(), user, identity.InstallAppInput{
			AppSlug: r.PathValue("app"), Organization: body.Organization, RepositoryNames: body.Repositories,
		}, requestContextFor(r))
		if err != nil {
			writeApplicationError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, newInstallationResponse(installed))
	})

	mux.HandleFunc("GET /api/v1/app", func(w http.ResponseWriter, r *http.Request) {
		if auth, ok := requireAppJWT(w, r, apps); ok {
			writeJSON(w, http.StatusOK, newGitHubAppResponse(auth.App()))
		}
	})
	mux.HandleFunc("GET /api/v1/app/installations", func(w http.ResponseWriter, r *http.Request) {
		auth, ok := requireAppJWT(w, r, apps)
		if !ok {
			return
		}
		found, err := apps.ListInstallations(r.Context(), auth)
		if err != nil {
			writeApplicationError(w, err)
			return
		}
		options, err := ParsePageOptions(r.URL.Query())
		if err != nil {
			WriteValidationError(w, "installation", "page", "invalid", err.Error())
			return
		}
		page := Paginate(found, options)
		SetPaginationHeaders(w, r, options, page.Total)
		out := make([]githubInstallationResponse, 0, len(page.Items))
		for _, item := range page.Items {
			out = append(out, newInstallationResponse(item))
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("GET /api/v1/app/installations/{installation}", func(w http.ResponseWriter, r *http.Request) {
		auth, ok := requireAppJWT(w, r, apps)
		if !ok {
			return
		}
		id, ok := installationNumber(w, r)
		if !ok {
			return
		}
		installed, err := apps.GetInstallation(r.Context(), auth, id)
		if err != nil {
			writeApplicationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, newInstallationResponse(installed))
	})
	mux.HandleFunc("POST /api/v1/app/installations/{installation}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		auth, ok := requireAppJWT(w, r, apps)
		if !ok {
			return
		}
		id, ok := installationNumber(w, r)
		if !ok {
			return
		}
		var body struct {
			RepositoryIDs []string `json:"repository_ids"`
		}
		if r.ContentLength != 0 && !decodeJSON(w, r, &body) {
			return
		}
		token, err := apps.MintInstallationToken(r.Context(), auth, id, body.RepositoryIDs, requestContextFor(r))
		if err != nil {
			writeApplicationError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, installationTokenResponse{
			Token: token.Token, ExpiresAt: NewAPITimestamp(token.ExpiresAt), Permissions: token.Permissions,
		})
	})

	manage := func(change identity.InstallationChange) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var user identity.User
			var app identity.AppAuthentication
			var ok bool
			if strings.Contains(authorizationToken(r), ".") && change != identity.InstallationSelectRepos {
				app, ok = requireAppJWT(w, r, apps)
			} else {
				var digest []byte
				user, digest, ok = requireInteractiveSession(w, r, accounts)
				ok = ok && requireCSRF(w, r, digest)
			}
			if !ok {
				return
			}
			id, ok := installationNumber(w, r)
			if !ok {
				return
			}
			var body struct {
				RepositoryNames []string `json:"repository_names"`
			}
			if change == identity.InstallationSelectRepos && !decodeJSON(w, r, &body) {
				return
			}
			item, err := apps.ManageInstallation(r.Context(), user, app, id, change, body.RepositoryNames, requestContextFor(r))
			if err != nil {
				writeApplicationError(w, err)
				return
			}
			if change == identity.InstallationSelectRepos {
				writeJSON(w, http.StatusOK, newInstallationResponse(item))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}
	mux.HandleFunc("PUT /api/v1/app/installations/{installation}/suspended", manage(identity.InstallationSuspend))
	mux.HandleFunc("DELETE /api/v1/app/installations/{installation}/suspended", manage(identity.InstallationUnsuspend))
	mux.HandleFunc("DELETE /api/v1/app/installations/{installation}", manage(identity.InstallationUninstall))
	mux.HandleFunc("PATCH /api/v1/app/installations/{installation}/repositories", manage(identity.InstallationSelectRepos))

	mux.HandleFunc("DELETE /api/v1/installation/token", func(w http.ResponseWriter, r *http.Request) {
		if err := apps.RevokeInstallationToken(r.Context(), authorizationToken(r), requestContextFor(r)); err != nil {
			writeApplicationError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/v1/installation/repositories", func(w http.ResponseWriter, r *http.Request) {
		credential, err := apps.ResolveInstallationToken(r.Context(), authorizationToken(r))
		if err != nil {
			writeApplicationError(w, err)
			return
		}
		options, err := ParsePageOptions(r.URL.Query())
		if err != nil {
			WriteValidationError(w, "repository", "page", "invalid", err.Error())
			return
		}
		principal := repository.PrincipalForCredential(identity.AccessCredential{Installation: &credential})
		page, err := repos.ListInstallationRepositories(r.Context(), principal, options.PerPage, (options.Page-1)*options.PerPage)
		if err != nil {
			writeApplicationError(w, err)
			return
		}
		items := make([]repositoryResponse, 0, len(page.Repositories))
		for _, row := range page.Repositories {
			items = append(items, newRepositoryResponse(row, credential.OwnerLogin, repository.LevelRead))
		}
		SetPaginationHeaders(w, r, options, page.Total)
		writeJSON(w, http.StatusOK, struct {
			TotalCount   int                  `json:"total_count"`
			Repositories []repositoryResponse `json:"repositories"`
		}{TotalCount: page.Total, Repositories: items})
	})
}

func requireAppJWT(w http.ResponseWriter, r *http.Request, apps *identity.AppService) (identity.AppAuthentication, bool) {
	scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		writeApplicationError(w, identity.ErrAppJWTInvalid)
		return identity.AppAuthentication{}, false
	}
	app, err := apps.Authenticate(r.Context(), authorizationToken(r))
	if err != nil {
		writeApplicationError(w, err)
		return identity.AppAuthentication{}, false
	}
	return app, true
}

func installationNumber(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("installation"), 10, 64)
	if err != nil || id < 1 {
		writeApplicationError(w, identity.ErrInstallationNotFound)
		return 0, false
	}
	return id, true
}

func newAppAccount(login string, org bool) appAccountResponse {
	kind := "User"
	if org {
		kind = "Organization"
	}
	return appAccountResponse{Login: login, Type: kind}
}

func newGitHubAppResponse(app identity.GitHubApp) githubAppResponse {
	return githubAppResponse{ID: app.ID, Slug: app.Slug, Name: app.Name, Description: app.Description,
		ExternalURL: app.HomepageURL, Owner: newAppAccount(app.OwnerLogin, app.OwnerIsOrg),
		ClientID: app.ClientID, Permissions: app.Permissions, CreatedAt: NewAPITimestamp(app.CreatedAt)}
}

func newInstallationResponse(installation identity.Installation) githubInstallationResponse {
	return githubInstallationResponse{ID: installation.ID, AppID: installation.AppID,
		Account: newAppAccount(installation.TargetLogin, installation.TargetIsOrg), RepositorySelection: "selected",
		RepositoryNames: installation.RepositoryNames, CreatedAt: NewAPITimestamp(installation.CreatedAt),
		SuspendedAt: timestampPointer(installation.SuspendedAt)}
}

func writeApplicationError(w http.ResponseWriter, err error) {
	status, message, code := http.StatusInternalServerError, "the request could not be completed", ""
	switch {
	case errors.Is(err, identity.ErrInteractiveRequired), errors.Is(err, identity.ErrAppJWTInvalid),
		errors.Is(err, identity.ErrInvalidToken):
		status, message = http.StatusUnauthorized, "not authenticated"
	case errors.Is(err, identity.ErrAppJWTExpired), errors.Is(err, identity.ErrOAuthAccessExpired),
		errors.Is(err, identity.ErrInstallationTokenExpired):
		status, message, code = http.StatusUnauthorized, err.Error(), "credential_expired"
	case errors.Is(err, identity.ErrInstallationSuspended):
		status, message, code = http.StatusForbidden, "installation is suspended", "installation_suspended"
	case errors.Is(err, identity.ErrAppForbidden), errors.Is(err, repository.ErrForbidden):
		status, message = http.StatusForbidden, "you do not have permission to do this"
	case errors.Is(err, identity.ErrAppNotFound), errors.Is(err, identity.ErrOAuthAppNotFound),
		errors.Is(err, identity.ErrInstallationNotFound):
		status, message = http.StatusNotFound, "not found"
	case errors.Is(err, identity.ErrAppSlugTaken), errors.Is(err, identity.ErrInstallationAlreadyLive):
		status, message = http.StatusConflict, err.Error()
	case errors.Is(err, identity.ErrAppInvalidRequest), errors.Is(err, identity.ErrInstallationRepository),
		errors.Is(err, identity.ErrOAuthInvalidRequest), errors.Is(err, identity.ErrOAuthInvalidScope),
		errors.Is(err, identity.ErrOAuthInvalidRedirect):
		WriteValidationError(w, "application", "", "invalid", err.Error())
		return
	}
	if code == "" {
		WriteAPIError(w, status, message)
		return
	}
	WriteAPIError(w, status, message, FieldError{Resource: "credential", Code: code, Message: message})
}
