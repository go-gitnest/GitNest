package api_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/issues"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/go-gitnest/GitNest/internal/transport/http/api"
	githttp "github.com/go-gitnest/GitNest/internal/transport/http/git"
	"github.com/google/uuid"
)

type appCredentialFixture struct {
	mux             *http.ServeMux
	store           *identity.PostgresStore
	accounts        *identity.Service
	repos           *repository.Service
	actor           identity.User
	selected, other repository.Repository
	session, csrf   string
	now             time.Time
}

func newAppCredentialFixture(t *testing.T) *appCredentialFixture {
	t.Helper()
	schema := postgrestest.NewSchema(t)
	db := schema.Client.DB
	f := &appCredentialFixture{store: identity.NewPostgresStore(db), now: time.Now().UTC().Truncate(time.Second)}
	apps := identity.NewAppService(f.store).WithClock(func() time.Time { return f.now })
	oauth := identity.NewOAuthService(f.store)
	f.accounts = identity.NewService(f.store, identity.Argon2idHasher{}).WithAppCredentials(oauth, apps)
	f.actor = identity.User{ID: uuid.NewString(), Username: "app-owner", Status: identity.StatusActive}
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO users (id, username, username_folded, email, password_hash)
		VALUES ($1, $2, $2, 'app-owner@example.com', 'fixture')`, f.actor.ID, f.actor.Username); err != nil {
		t.Fatal(err)
	}

	f.session, f.csrf = issueCredentialSession(t, f.store, f.actor.ID, f.now)
	orgs := organizations.NewService(organizations.NewPostgresStore(db))
	f.repos = repository.NewService(repository.NewPostgresStore(db)).WithOrganizationAccess(orgs)
	actor := repository.User(f.actor.ID, false)
	createRepo := func(name string) repository.Repository {
		item, err := f.repos.Create(ctx, repository.CreateInput{Actor: actor, OwnerID: f.actor.ID, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	f.selected, f.other = createRepo("selected"), createRepo("other")
	if _, err := orgs.Create(ctx, organizations.CreateInput{Actor: actor, Login: "app-organization"}); err != nil {
		t.Fatal(err)
	}

	f.mux = http.NewServeMux()
	api.RegisterAccounts(f.mux, f.accounts, "https://gitnest.example")
	api.RegisterOAuth(f.mux, f.accounts, f.accounts, oauth)
	api.RegisterGitHubApps(f.mux, f.accounts, apps, f.repos)
	api.RegisterRepositories(f.mux, f.accounts, f.accounts, f.repos, nil)
	api.RegisterOrganizations(f.mux, f.accounts, f.accounts, orgs, f.repos)
	api.RegisterIssues(f.mux, f.accounts, f.accounts, f.repos, issues.NewService(f.repos, issues.NewPostgresStore(db)))
	return f
}

func issueCredentialSession(t *testing.T, store *identity.PostgresStore, userID string, now time.Time) (string, string) {
	t.Helper()
	session, sessionHash, err := identity.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	csrf, csrfHash, err := identity.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSession(t.Context(), identity.NewSession{ID: uuid.NewString(), UserID: userID,
		TokenHash: sessionHash, CSRFTokenHash: csrfHash, ExpiresAt: now.Add(12 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	return session, csrf
}

func (f *appCredentialFixture) request(t *testing.T, method, path, body, bearer string, session bool, want int) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	if session {
		request.AddCookie(&http.Cookie{Name: api.SessionCookie, Value: f.session})
		request.Header.Set(api.CSRFTokenHeader, f.csrf)
	}
	if body != "" {
		kind := "application/json"
		if strings.HasPrefix(path, "/login/oauth/") {
			kind = "application/x-www-form-urlencoded"
		}
		request.Header.Set("Content-Type", kind)
	}
	result := httptest.NewRecorder()
	f.mux.ServeHTTP(result, request)
	if result.Code != want {
		t.Fatalf("%s %s returned %d, want %d, body %s", method, strings.Split(path, "?")[0], result.Code, want, result.Body)
	}
	return result
}

func decodeCredentialJSON[T any](t *testing.T, response *httptest.ResponseRecorder) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestW49OAuthAuthorizationCodeFlow(t *testing.T) {
	f := newAppCredentialFixture(t)
	const redirect = "https://client.example/callback?from=gitnest"
	type appRegistration struct {
		ID     string `json:"client_id"`
		Secret string `json:"client_secret"`
	}
	register := func(public bool) appRegistration {
		return decodeCredentialJSON[appRegistration](t, f.request(t, http.MethodPost, "/api/v1/user/oauth-apps",
			fmt.Sprintf(`{"name":"Example client","homepage_url":"https://client.example","callback_urls":[%q],"scopes":["repo","read:org"],"public_client":%t}`, redirect, public),
			"", true, http.StatusCreated))
	}
	app := register(true)
	confidential := register(false)
	if app.ID == "" || app.Secret != "" || confidential.Secret == "" {
		t.Fatal("registration returned incorrect client credentials")
	}
	verifier, _, err := identity.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	challenge := sha256.Sum256([]byte(verifier))
	form := url.Values{
		"client_id": {app.ID}, "redirect_uri": {redirect}, "response_type": {"code"}, "state": {"first"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"},
		"scope": {"repo read:org"}, "granted_scope": {"repo"}, "action": {"approve"},
	}
	authorize := func(want int) url.Values {
		t.Helper()
		result := f.request(t, http.MethodPost, "/login/oauth/authorize", form.Encode(), "", true, want)
		if want != http.StatusSeeOther {
			if result.Header().Get("Location") != "" {
				t.Fatal("invalid authorization redirected")
			}
			return nil
		}
		target, err := url.Parse(result.Header().Get("Location"))
		if err != nil || target.Host != "client.example" || target.Path != "/callback" || target.Query().Get("from") != "gitnest" {
			t.Fatal("authorization redirected outside the registered callback")
		}
		return target.Query()
	}
	form.Set("redirect_uri", "https://client.example/callback?from=other")
	authorize(http.StatusBadRequest)
	form.Set("redirect_uri", redirect)
	form.Set("state", "")
	authorize(http.StatusBadRequest)
	form.Set("state", "missing-pkce")
	encodedChallenge := form.Get("code_challenge")
	form.Del("code_challenge")
	authorize(http.StatusBadRequest)
	form.Set("code_challenge", encodedChallenge)
	form.Set("state", "first")
	page := f.request(t, http.MethodGet, "/login/oauth/authorize?"+form.Encode(), "", "", true, http.StatusOK)
	csrf := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if len(csrf) != 2 || !strings.Contains(page.Body.String(), "read:org") {
		t.Fatal("consent page did not contain the requested grant and a session-bound form")
	}
	f.csrf = csrf[1]
	form.Set("action", "deny")
	denied := authorize(http.StatusSeeOther)
	if denied.Get("error") != "access_denied" || denied.Get("state") != "first" || denied.Has("code") {
		t.Fatal("denial did not return the OAuth callback error")
	}
	form.Set("action", "approve")
	authorize(http.StatusBadRequest)
	form.Set("state", "second")
	code := authorize(http.StatusSeeOther).Get("code")
	if code == "" {
		t.Fatal("authorization did not return a code")
	}

	tokenForm := url.Values{"client_id": {app.ID}, "grant_type": {"authorization_code"},
		"code": {code}, "redirect_uri": {redirect + "&different=1"}, "code_verifier": {verifier}}
	const exchange = "/login/oauth/access_token"
	f.request(t, http.MethodPost, exchange, tokenForm.Encode(), "", false, http.StatusBadRequest)
	tokenForm.Set("redirect_uri", redirect)
	tokenForm.Set("code_verifier", strings.Repeat("a", 43))
	f.request(t, http.MethodPost, exchange, tokenForm.Encode(), "", false, http.StatusBadRequest)
	tokenForm.Set("code_verifier", verifier)
	type oauthResponse struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Scope   string `json:"scope"`
	}
	token := decodeCredentialJSON[oauthResponse](t, f.request(t, http.MethodPost, exchange, tokenForm.Encode(), "", false, http.StatusOK))
	if token.Scope != "repo" || token.Access == "" || token.Refresh == "" {
		t.Fatal("exchange did not preserve the consent scope")
	}
	f.request(t, http.MethodPost, exchange, tokenForm.Encode(), "", false, http.StatusBadRequest)
	const repoURL = "/api/v1/repos/app-owner/selected"
	f.request(t, http.MethodGet, repoURL, "", token.Access, false, http.StatusOK)
	f.request(t, http.MethodGet, "/api/v1/orgs/app-organization/members", "", token.Access, false, http.StatusForbidden)

	const list = "/api/v1/user/authorized-apps"
	listed := f.request(t, http.MethodGet, list, "", "", true, http.StatusOK)
	if !strings.Contains(listed.Body.String(), app.ID) || strings.Contains(listed.Body.String(), token.Access) {
		t.Fatal("authorized-app listing did not contain safe metadata")
	}
	review := f.request(t, http.MethodGet, "/api/v1/orgs/app-organization/oauth-authorizations", "", "", true, http.StatusOK)
	if !strings.Contains(review.Body.String(), app.ID) {
		t.Fatal("organization access review did not contain the active grant")
	}

	refreshForm := url.Values{"client_id": {app.ID}, "grant_type": {"refresh_token"}, "refresh_token": {token.Refresh}}
	rotated := decodeCredentialJSON[oauthResponse](t, f.request(t, http.MethodPost, exchange, refreshForm.Encode(), "", false, http.StatusOK))
	f.request(t, http.MethodPost, exchange, refreshForm.Encode(), "", false, http.StatusBadRequest)
	f.request(t, http.MethodGet, repoURL, "", token.Access, false, http.StatusUnauthorized)
	f.request(t, http.MethodGet, repoURL, "", rotated.Access, false, http.StatusOK)
	f.request(t, http.MethodDelete, list+"/"+app.ID, "", "", true, http.StatusNoContent)
	f.request(t, http.MethodGet, repoURL, "", rotated.Access, false, http.StatusUnauthorized)

	form.Set("client_id", confidential.ID)
	form.Set("state", "confidential")
	form.Del("code_challenge")
	form.Del("code_challenge_method")
	tokenForm.Set("code", authorize(http.StatusSeeOther).Get("code"))
	tokenForm.Set("client_id", confidential.ID)
	tokenForm.Del("code_verifier")
	f.request(t, http.MethodPost, exchange, tokenForm.Encode(), "", false, http.StatusUnauthorized)
	tokenForm.Set("client_secret", confidential.Secret)
	single := decodeCredentialJSON[oauthResponse](t, f.request(t, http.MethodPost, exchange, tokenForm.Encode(), "", false, http.StatusOK))
	f.request(t, http.MethodPost, "/login/oauth/revoke", url.Values{
		"client_id": {confidential.ID}, "client_secret": {confidential.Secret}, "token": {single.Access},
	}.Encode(), "", false, http.StatusOK)
	f.request(t, http.MethodGet, repoURL, "", single.Access, false, http.StatusUnauthorized)
}

func TestW410GitHubAppInstallationFlow(t *testing.T) {
	f := newAppCredentialFixture(t)
	const appPath = "/api/v1/apps/issue-app"
	created := decodeCredentialJSON[struct {
		App struct {
			ID       int64  `json:"id"`
			ClientID string `json:"client_id"`
		} `json:"app"`
		PrivateKey   string `json:"private_key"`
		ClientSecret string `json:"client_secret"`
	}](t, f.request(t, http.MethodPost, "/api/v1/apps",
		`{"name":"Issue App","homepage_url":"https://client.example","permissions":{"contents":"read","issues":"write"}}`,
		"", true, http.StatusCreated))
	block, _ := pem.Decode([]byte(created.PrivateKey))
	if block == nil || created.ClientSecret == "" {
		t.Fatal("app registration did not return one-time credentials")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	public := f.request(t, http.MethodGet, appPath, "", "", false, http.StatusOK)
	if strings.Contains(public.Body.String(), "PRIVATE KEY") || strings.Contains(public.Body.String(), created.ClientSecret) {
		t.Fatal("public response included a credential")
	}
	installed := decodeCredentialJSON[struct{ ID int64 }](t, f.request(t, http.MethodPost, appPath+"/installations",
		`{"repository_names":["selected"]}`, "", true, http.StatusCreated))
	path := fmt.Sprintf("/api/v1/app/installations/%d", installed.ID)
	signed := func() string {
		return signedAppJWT(t, key, created.App.ClientID, f.now.Add(-time.Minute), f.now.Add(8*time.Minute))
	}
	bearer := signed()
	f.request(t, http.MethodGet, "/api/v1/app", "", bearer, false, http.StatusOK)
	f.request(t, http.MethodGet, "/api/v1/me", "", bearer, false, http.StatusUnauthorized)
	f.request(t, http.MethodGet, "/api/v1/me", "", created.ClientSecret, false, http.StatusUnauthorized)
	expiredJWT := signedAppJWT(t, key, created.App.ID, f.now.Add(-5*time.Minute), f.now.Add(-time.Second))
	f.request(t, http.MethodGet, "/api/v1/app", "", expiredJWT, false, http.StatusUnauthorized)
	cut := strings.LastIndex(bearer, ".") + 1
	signature, _ := base64.RawURLEncoding.DecodeString(bearer[cut:])
	signature[0] ^= 1
	f.request(t, http.MethodGet, "/api/v1/app", "", bearer[:cut]+base64.RawURLEncoding.EncodeToString(signature), false, http.StatusUnauthorized)

	type tokenResponse struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	mint := func() tokenResponse {
		return decodeCredentialJSON[tokenResponse](t, f.request(t, http.MethodPost, path+"/access_tokens", "",
			signed(), false, http.StatusCreated))
	}
	token := mint()
	if token.Token == "" || !token.ExpiresAt.After(f.now) || token.ExpiresAt.Sub(f.now) > time.Hour {
		t.Fatal("invalid installation token lifetime")
	}
	const selectedPath = "/api/v1/repos/app-owner/selected"
	const otherPath = "/api/v1/repos/app-owner/other"
	f.request(t, http.MethodGet, selectedPath, "", token.Token, false, http.StatusOK)
	f.request(t, http.MethodGet, otherPath, "", token.Token, false, http.StatusNotFound)
	f.request(t, http.MethodGet, "/api/v1/me", "", token.Token, false, http.StatusUnauthorized)
	f.request(t, http.MethodPost, path+"/access_tokens", fmt.Sprintf(`{"repository_ids":[%q]}`, f.other.ID),
		bearer, false, http.StatusUnprocessableEntity)
	list := f.request(t, http.MethodGet, "/api/v1/installation/repositories", "", token.Token, false, http.StatusOK)
	if !strings.Contains(list.Body.String(), "app-owner/selected") || strings.Contains(list.Body.String(), "app-owner/other") {
		t.Fatal("installation listing disclosed a repository outside the selection")
	}
	createdIssue := f.request(t, http.MethodPost, selectedPath+"/issues", `{"title":"Opened by the app","body":"example"}`,
		token.Token, false, http.StatusCreated)
	if !strings.Contains(createdIssue.Body.String(), "issue-app[bot]") {
		t.Fatal("issue author was not attributed to the app")
	}
	closed := f.request(t, http.MethodPatch, selectedPath+"/issues/1", `{"state":"closed"}`, token.Token, false, http.StatusOK)
	if !strings.Contains(closed.Body.String(), `"closed_by":{"login":"issue-app[bot]"}`) {
		t.Fatal("issue closure was not attributed to the app")
	}
	auth, err := githttp.NewTokenAuthenticator(f.accounts, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/app-owner/selected.git/info/refs", nil)
	req.SetBasicAuth("x-access-token", token.Token)
	principal := auth.Principal(req)
	for _, repo := range []repository.Repository{f.selected, f.other} {
		_, _, err := f.repos.ResolveAndRequire(t.Context(), principal, f.actor.ID, repo.Name, repository.LevelRead)
		if (err == nil) != (repo.ID == f.selected.ID) {
			t.Fatalf("Git and REST disagreed for %s: %v", repo.Name, err)
		}
	}

	f.now = f.now.Add(time.Hour + time.Second)
	f.request(t, http.MethodGet, selectedPath, "", token.Token, false, http.StatusUnauthorized)
	fresh := mint()
	f.request(t, http.MethodGet, selectedPath, "", fresh.Token, false, http.StatusOK)
	sibling := mint()
	f.request(t, http.MethodDelete, "/api/v1/installation/token", "", fresh.Token, false, http.StatusNoContent)
	f.request(t, http.MethodGet, selectedPath, "", fresh.Token, false, http.StatusUnauthorized)
	f.request(t, http.MethodGet, selectedPath, "", sibling.Token, false, http.StatusOK)

	f.request(t, http.MethodPut, path+"/suspended", "", signed(), false, http.StatusNoContent)
	blocked := f.request(t, http.MethodGet, selectedPath, "", sibling.Token, false, http.StatusForbidden)
	if !strings.Contains(blocked.Body.String(), "installation_suspended") {
		t.Fatal("suspension did not produce its documented refusal")
	}
	f.request(t, http.MethodPost, path+"/access_tokens", "", signed(), false, http.StatusForbidden)
	f.request(t, http.MethodDelete, path+"/suspended", "", signed(), false, http.StatusNoContent)
	f.request(t, http.MethodGet, selectedPath, "", sibling.Token, false, http.StatusUnauthorized)
	f.request(t, http.MethodPut, path+"/suspended", "", "", true, http.StatusNoContent)
	f.request(t, http.MethodDelete, path+"/suspended", "", signed(), false, http.StatusForbidden)
	f.request(t, http.MethodDelete, path+"/suspended", "", "", true, http.StatusNoContent)
	beforeChange := mint()
	f.request(t, http.MethodPatch, path+"/repositories", `{"repository_names":["other"]}`, "", true, http.StatusOK)
	f.request(t, http.MethodGet, selectedPath, "", beforeChange.Token, false, http.StatusUnauthorized)
	afterChange := mint()
	f.request(t, http.MethodGet, otherPath, "", afterChange.Token, false, http.StatusOK)
	f.request(t, http.MethodGet, selectedPath, "", afterChange.Token, false, http.StatusNotFound)
	f.request(t, http.MethodDelete, path, "", signed(), false, http.StatusNoContent)
	f.request(t, http.MethodGet, otherPath, "", afterChange.Token, false, http.StatusUnauthorized)
	f.request(t, http.MethodPost, path+"/access_tokens", "", signed(), false, http.StatusNotFound)
}

func signedAppJWT(t *testing.T, key *rsa.PrivateKey, issuer any, issued, expires time.Time) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{"iss": issuer, "iat": issued.Unix(), "exp": expires.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	input := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(input))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(signature)
}
