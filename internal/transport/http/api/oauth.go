package api

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-gitnest/GitNest/internal/identity"
)

type csrfIssuer interface {
	RotateCSRFToken(context.Context, string) (string, error)
}

type oauthAppRequest struct {
	Name         string   `json:"name"`
	HomepageURL  string   `json:"homepage_url"`
	CallbackURLs []string `json:"callback_urls"`
	Scopes       []string `json:"scopes"`
	PublicClient bool     `json:"public_client"`
}

type createdOAuthAppResponse struct {
	ClientID     string       `json:"client_id"`
	ClientSecret string       `json:"client_secret,omitempty"`
	Name         string       `json:"name"`
	HomepageURL  string       `json:"homepage_url"`
	CallbackURLs []string     `json:"callback_urls"`
	Scopes       []string     `json:"scopes"`
	PublicClient bool         `json:"public_client"`
	CreatedAt    APITimestamp `json:"created_at"`
}

type authorizedOAuthAppResponse struct {
	ClientID     string       `json:"client_id"`
	Name         string       `json:"name"`
	HomepageURL  string       `json:"homepage_url"`
	Login        string       `json:"login"`
	Scopes       []string     `json:"scopes"`
	AuthorizedAt APITimestamp `json:"authorized_at"`
}

type oauthTokenRequest struct {
	GrantType    string `json:"grant_type"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	Code         string `json:"code"`
	RedirectURI  string `json:"redirect_uri"`
	CodeVerifier string `json:"code_verifier"`
	RefreshToken string `json:"refresh_token"`
	Token        string `json:"token"`
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

type oauthErrorResponse struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

func RegisterOAuth(mux *http.ServeMux, accounts AccountService, csrf csrfIssuer, service *identity.OAuthService) {
	mux.HandleFunc("POST /api/v1/user/oauth-apps", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireInteractiveSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		var body oauthAppRequest
		if !decodeJSON(w, r, &body) {
			return
		}
		created, err := service.RegisterApp(r.Context(), user, identity.OAuthAppRegistration{
			Name: body.Name, HomepageURL: body.HomepageURL, CallbackURLs: body.CallbackURLs,
			RequestedScopes: body.Scopes, Public: body.PublicClient,
		}, requestContextFor(r))
		if err != nil {
			writeApplicationError(w, err)
			return
		}
		app := created.App
		writeJSON(w, http.StatusCreated, createdOAuthAppResponse{
			ClientID: app.ClientID, ClientSecret: created.ClientSecret, Name: app.Name, HomepageURL: app.HomepageURL,
			CallbackURLs: app.CallbackURLs, Scopes: app.RequestedScopes, PublicClient: app.Public, CreatedAt: NewAPITimestamp(app.CreatedAt),
		})
	})

	mux.HandleFunc("GET /api/v1/user/authorized-apps", func(w http.ResponseWriter, r *http.Request) {
		user, _, ok := requireInteractiveSession(w, r, accounts)
		if !ok {
			return
		}
		items, err := service.ListAuthorizedApps(r.Context(), user)
		writeAuthorizedApps(w, r, items, err)
	})
	mux.HandleFunc("DELETE /api/v1/user/authorized-apps/{client_id}", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireInteractiveSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		if err := service.RevokeAuthorizedApp(r.Context(), user, r.PathValue("client_id"), requestContextFor(r)); err != nil {
			writeApplicationError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/v1/orgs/{org}/oauth-authorizations", func(w http.ResponseWriter, r *http.Request) {
		user, _, ok := requireInteractiveSession(w, r, accounts)
		if !ok {
			return
		}
		items, err := service.OrganizationAccessReview(r.Context(), user, r.PathValue("org"))
		writeAuthorizedApps(w, r, items, err)
	})

	mux.HandleFunc("GET /login/oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		user, _, ok := requireInteractiveSession(w, r, accounts)
		if !ok {
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || repeatedValues(query) {
			writeOAuthError(w, identity.ErrOAuthInvalidRequest)
			return
		}
		input := oauthAuthorizationRequest(query)
		consent, err := service.PreviewConsent(r.Context(), user, input)
		if err != nil {
			writeOAuthError(w, err)
			return
		}
		value, err := csrf.RotateCSRFToken(r.Context(), accessToken(r))
		if err != nil {
			writeOAuthError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Referrer-Policy", "no-referrer")
		_ = consentPage.Execute(w, struct {
			AppName string
			Login   string
			CSRF    string
			Fields  []consentField
			Scopes  []string
		}{
			AppName: consent.App.Name, Login: user.Username, CSRF: value, Scopes: consent.Scopes,
			Fields: []consentField{
				{"client_id", input.ClientID}, {"redirect_uri", input.RedirectURI},
				{"state", input.State}, {"response_type", input.ResponseType},
				{"scope", strings.Join(consent.Scopes, " ")}, {"code_challenge", input.Challenge},
				{"code_challenge_method", input.ChallengeType},
			},
		})
	})

	mux.HandleFunc("POST /login/oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireInteractiveSession(w, r, accounts)
		if !ok {
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
		if err := r.ParseForm(); err != nil || repeatedValues(r.PostForm) {
			writeOAuthError(w, identity.ErrOAuthInvalidRequest)
			return
		}
		if provided := r.PostForm.Get("csrf_token"); provided != "" && r.Header.Get(CSRFTokenHeader) == "" {
			r.Header.Set(CSRFTokenHeader, provided)
		}
		if !requireCSRF(w, r, digest) {
			return
		}
		action := r.PostForm.Get("action")
		if action != "approve" && action != "deny" {
			writeOAuthError(w, identity.ErrOAuthInvalidRequest)
			return
		}
		result, err := service.ConfirmConsent(r.Context(), user, oauthAuthorizationRequest(r.PostForm),
			r.PostForm["granted_scope"], action == "approve", requestContextFor(r))
		if err != nil && !errors.Is(err, identity.ErrOAuthConsentDenied) {
			writeOAuthError(w, err)
			return
		}
		callback, parseErr := url.Parse(result.RedirectURI)
		if parseErr != nil {
			writeOAuthError(w, identity.ErrOAuthInvalidRedirect)
			return
		}
		values := callback.Query()
		values.Set("state", result.State)
		if errors.Is(err, identity.ErrOAuthConsentDenied) {
			values.Set("error", "access_denied")
			values.Set("error_description", "The user denied the authorization request.")
		} else {
			values.Set("code", result.Code)
		}
		callback.RawQuery = values.Encode()
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Location", callback.String())
		w.WriteHeader(http.StatusSeeOther)
	})

	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		body, ok := readOAuthTokenRequest(w, r)
		if !ok {
			return
		}
		client := identity.OAuthClient{ID: body.ClientID, Secret: body.ClientSecret}
		var pair identity.OAuthTokenPair
		var err error
		switch body.GrantType {
		case "", "authorization_code":
			pair, err = service.ExchangeCode(r.Context(), identity.OAuthCodeExchange{
				Client: client, Code: body.Code, RedirectURI: body.RedirectURI, Verifier: body.CodeVerifier,
			}, requestContextFor(r))
		case "refresh_token":
			pair, err = service.Refresh(r.Context(), client, body.RefreshToken, requestContextFor(r))
		default:
			writeJSON(w, http.StatusBadRequest, oauthErrorResponse{"unsupported_grant_type", "This grant type is unsupported."})
			return
		}
		if err != nil {
			writeOAuthError(w, err)
			return
		}
		w.Header().Set("Pragma", "no-cache")
		writeJSON(w, http.StatusOK, oauthTokenResponse{AccessToken: pair.AccessToken, TokenType: "bearer",
			ExpiresIn: int(identity.OAuthAccessLifetime.Seconds()), RefreshToken: pair.RefreshToken, Scope: strings.Join(pair.Scopes, " ")})
	})

	mux.HandleFunc("POST /login/oauth/revoke", func(w http.ResponseWriter, r *http.Request) {
		body, ok := readOAuthTokenRequest(w, r)
		if !ok {
			return
		}
		if body.Token == "" {
			writeOAuthError(w, identity.ErrOAuthInvalidRequest)
			return
		}
		if err := service.RevokeToken(r.Context(), identity.OAuthClient{ID: body.ClientID, Secret: body.ClientSecret},
			body.Token, requestContextFor(r)); err != nil {
			writeOAuthError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
	})
}

func requireInteractiveSession(w http.ResponseWriter, r *http.Request, accounts AccountService) (identity.User, []byte, bool) {
	if token := accessToken(r); token != "" {
		user, _, digest, err := accounts.ResolveSession(r.Context(), token)
		if err == nil && len(digest) > 0 {
			return user, digest, true
		}
	}
	writeApplicationError(w, identity.ErrInteractiveRequired)
	return identity.User{}, nil, false
}

func writeAuthorizedApps(w http.ResponseWriter, r *http.Request, items []identity.AuthorizedOAuthApp, err error) {
	if err != nil {
		writeApplicationError(w, err)
		return
	}
	options, err := ParsePageOptions(r.URL.Query())
	if err != nil {
		WriteValidationError(w, "oauth_authorization", "page", "invalid", err.Error())
		return
	}
	page := Paginate(items, options)
	SetPaginationHeaders(w, r, options, page.Total)
	result := make([]authorizedOAuthAppResponse, 0, len(page.Items))
	for _, app := range page.Items {
		result = append(result, authorizedOAuthAppResponse{ClientID: app.ClientID, Name: app.Name,
			HomepageURL: app.HomepageURL, Login: app.Username, Scopes: listScopes(app.Scopes),
			AuthorizedAt: NewAPITimestamp(app.AuthorizedAt)})
	}
	writeJSON(w, http.StatusOK, result)
}

func listScopes(scopes []string) []string {
	if scopes == nil {
		return []string{}
	}
	return scopes
}

func oauthAuthorizationRequest(form url.Values) identity.OAuthAuthorizeRequest {
	var scopes []string
	if form.Has("scope") {
		scopes = strings.FieldsFunc(form.Get("scope"), func(r rune) bool { return r == ' ' || r == ',' || r == '\t' })
		if scopes == nil {
			scopes = []string{}
		}
	}
	responseType := form.Get("response_type")
	if responseType == "" {
		responseType = "code"
	}
	return identity.OAuthAuthorizeRequest{ClientID: form.Get("client_id"), RedirectURI: form.Get("redirect_uri"),
		State: form.Get("state"), ResponseType: responseType, Scope: scopes, Challenge: form.Get("code_challenge"),
		ChallengeType: form.Get("code_challenge_method")}
}

func repeatedValues(form url.Values) bool {
	for name, values := range form {
		if name != "granted_scope" && len(values) > 1 {
			return true
		}
	}
	return false
}

func readOAuthTokenRequest(w http.ResponseWriter, r *http.Request) (oauthTokenRequest, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	var body oauthTokenRequest
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch contentType {
	case "application/json":
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF {
			writeOAuthError(w, identity.ErrOAuthInvalidRequest)
			return oauthTokenRequest{}, false
		}
	case "application/x-www-form-urlencoded":
		if err := r.ParseForm(); err != nil || repeatedValues(r.PostForm) {
			writeOAuthError(w, identity.ErrOAuthInvalidRequest)
			return oauthTokenRequest{}, false
		}
		body = oauthTokenRequest{
			GrantType: r.PostForm.Get("grant_type"), ClientID: r.PostForm.Get("client_id"),
			ClientSecret: r.PostForm.Get("client_secret"), Code: r.PostForm.Get("code"),
			RedirectURI: r.PostForm.Get("redirect_uri"), CodeVerifier: r.PostForm.Get("code_verifier"),
			RefreshToken: r.PostForm.Get("refresh_token"), Token: r.PostForm.Get("token"),
		}
	default:
		writeOAuthError(w, identity.ErrOAuthInvalidRequest)
		return oauthTokenRequest{}, false
	}
	if id, secret, ok := r.BasicAuth(); ok {
		if body.ClientSecret != "" || (body.ClientID != "" && id != body.ClientID) {
			writeOAuthError(w, identity.ErrOAuthInvalidRequest)
			return oauthTokenRequest{}, false
		}
		body.ClientID, body.ClientSecret = id, secret
	}
	return body, true
}

func writeOAuthError(w http.ResponseWriter, err error) {
	status, code, message := http.StatusBadRequest, "invalid_request", "The OAuth request is invalid."
	switch {
	case errors.Is(err, identity.ErrOAuthInvalidClient), errors.Is(err, identity.ErrOAuthAppNotFound):
		status, code, message = http.StatusUnauthorized, "invalid_client", "OAuth client authentication failed."
	case errors.Is(err, identity.ErrOAuthInvalidGrant), errors.Is(err, identity.ErrOAuthPKCEMismatch):
		code, message = "invalid_grant", "The OAuth grant is invalid, expired, or used."
	case errors.Is(err, identity.ErrOAuthInvalidScope):
		code, message = "invalid_scope", "The requested OAuth scope is invalid."
	case errors.Is(err, identity.ErrOAuthInvalidRedirect), errors.Is(err, identity.ErrOAuthStateAlreadyUsed),
		errors.Is(err, identity.ErrOAuthInvalidState), errors.Is(err, identity.ErrOAuthPKCERequired):
		message = err.Error()
	case errors.Is(err, identity.ErrOAuthInvalidRequest):
	default:
		status, code, message = http.StatusInternalServerError, "server_error", "The request could not be completed."
	}
	writeJSON(w, status, oauthErrorResponse{Error: code, Description: message})
}

type consentField struct{ Name, Value string }

var consentPage = template.Must(template.New("oauth-consent").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Authorize {{.AppName}}</title>
<main>
<h1>Authorize {{.AppName}}</h1>
<p>Signed in as {{.Login}}.</p>
<form action="/login/oauth/authorize" method="post">
<input type="hidden" name="csrf_token" value="{{.CSRF}}">
{{range .Fields}}<input type="hidden" name="{{.Name}}" value="{{.Value}}">
{{end}}{{if .Scopes}}<fieldset><legend>Allow access to</legend>
{{range .Scopes}}<div><label><input type="checkbox" name="granted_scope" value="{{.}}" checked> {{.}}</label></div>
{{end}}</fieldset>{{end}}
<button name="action" value="approve">Authorize</button>
<button name="action" value="deny">Deny</button>
</form>
</main>
</html>`))
