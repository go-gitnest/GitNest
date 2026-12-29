package identity

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
)

const (
	OAuthCodeLifetime    = 10 * time.Minute
	OAuthAccessLifetime  = time.Hour
	OAuthRefreshLifetime = 30 * 24 * time.Hour
	oauthCodePrefix      = "gn_oac_"
	oauthAccessPrefix    = "gn_oat_"
	oauthRefreshPrefix   = "gn_ort_"
)

var (
	ErrOAuthAppNotFound      = errors.New("OAuth app not found")
	ErrOAuthInvalidClient    = errors.New("OAuth client authentication failed")
	ErrOAuthInvalidRedirect  = errors.New("redirect URI is not registered")
	ErrOAuthInvalidRequest   = errors.New("invalid OAuth request")
	ErrOAuthInvalidScope     = errors.New("invalid OAuth scope")
	ErrOAuthInvalidState     = errors.New("OAuth state is missing or invalid")
	ErrOAuthStateAlreadyUsed = errors.New("OAuth state has already been used")
	ErrOAuthInvalidGrant     = errors.New("OAuth grant is invalid, expired, or used")
	ErrOAuthPKCERequired     = errors.New("a valid S256 PKCE challenge is required")
	ErrOAuthPKCEMismatch     = errors.New("PKCE verifier does not match")
	ErrOAuthAccessExpired    = errors.New("OAuth access token has expired")
	ErrOAuthConsentDenied    = errors.New("OAuth consent was denied")
	ErrInteractiveRequired   = errors.New("an interactive account session is required")
)

type OAuthApp struct {
	ClientID        string
	Name            string
	HomepageURL     string
	CallbackURLs    []string
	RequestedScopes []string
	Public          bool
	CreatedAt       time.Time
}

type OAuthAppRegistration struct {
	Name            string
	HomepageURL     string
	CallbackURLs    []string
	RequestedScopes []string
	Public          bool
}

type CreatedOAuthApp struct {
	App          OAuthApp
	ClientSecret string
}

type OAuthAuthorizeRequest struct {
	ClientID      string
	RedirectURI   string
	State         string
	ResponseType  string
	Scope         []string
	Challenge     string
	ChallengeType string
}

type OAuthConsent struct {
	App    OAuthApp
	Scopes []string
}

type OAuthConsentResult struct {
	Code        string
	RedirectURI string
	State       string
}

type OAuthClient struct {
	ID     string
	Secret string
}

type OAuthCodeExchange struct {
	Client      OAuthClient
	Code        string
	RedirectURI string
	Verifier    string
}

type OAuthTokenPair struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
	Scopes       []string
}

type AuthorizedOAuthApp struct {
	ClientID     string
	Name         string
	HomepageURL  string
	Username     string
	Scopes       []string
	AuthorizedAt time.Time
}

type OAuthService struct {
	store OAuthStore
	now   func() time.Time
}

// OAuthStore is the persistence seam for OAuth. It is separate from Store so
// existing account fakes do not need credential tables to compile.
type OAuthStore interface {
	RegisterOAuthApp(context.Context, User, OAuthApp, []byte, audit.RequestContext) (OAuthApp, error)
	FindOAuthApp(context.Context, string) (OAuthApp, string, []byte, error)
	RecordOAuthConsent(context.Context, User, string, OAuthAuthorizeRequest, []string, []byte, time.Time, audit.RequestContext) error
	ExchangeOAuthCode(context.Context, string, OAuthCodeExchange, time.Time, oauthTokenRecord, audit.RequestContext) ([]string, error)
	RefreshOAuthToken(context.Context, string, []byte, time.Time, oauthTokenRecord, audit.RequestContext) ([]string, error)
	RevokeOAuthToken(context.Context, string, []byte, audit.RequestContext) error
	ResolveOAuthToken(context.Context, []byte, time.Time) (User, error)
	ListOAuthAuthorizations(context.Context, string, string, string) ([]AuthorizedOAuthApp, error)
	RevokeOAuthAuthorization(context.Context, User, string, audit.RequestContext) error
}

func NewOAuthService(store OAuthStore) *OAuthService {
	return &OAuthService{store: store, now: time.Now}
}

func (s *OAuthService) RegisterApp(ctx context.Context, actor User, input OAuthAppRegistration, request audit.RequestContext) (CreatedOAuthApp, error) {
	if err := requireInteractiveUser(actor); err != nil {
		return CreatedOAuthApp{}, err
	}
	name := strings.TrimSpace(input.Name)
	if name == "" || len(name) > 255 || strings.ContainsRune(name, 0) || !validAppURL(input.HomepageURL, false) {
		return CreatedOAuthApp{}, ErrOAuthInvalidRequest
	}
	if len(input.CallbackURLs) == 0 || len(input.CallbackURLs) > 20 {
		return CreatedOAuthApp{}, ErrOAuthInvalidRedirect
	}
	var callbacks []string
	for _, callback := range input.CallbackURLs {
		if !validAppURL(callback, true) {
			return CreatedOAuthApp{}, ErrOAuthInvalidRedirect
		}
		if !slices.Contains(callbacks, callback) {
			callbacks = append(callbacks, callback)
		}
	}
	scopes, err := normalizeOAuthScopes(input.RequestedScopes)
	if err != nil {
		return CreatedOAuthApp{}, err
	}
	clientID, _, err := newPrefixedToken("gn_oauth_")
	if err != nil {
		return CreatedOAuthApp{}, err
	}
	var secret string
	var digest []byte
	if !input.Public {
		secret, digest, err = NewToken()
		if err != nil {
			return CreatedOAuthApp{}, err
		}
	}
	app := OAuthApp{ClientID: clientID, Name: name, HomepageURL: input.HomepageURL,
		CallbackURLs: callbacks, RequestedScopes: scopes, Public: input.Public}
	app, err = s.store.RegisterOAuthApp(ctx, actor, app, digest, request)
	if err != nil {
		return CreatedOAuthApp{}, err
	}
	return CreatedOAuthApp{App: app, ClientSecret: secret}, nil
}

func (s *OAuthService) PreviewConsent(ctx context.Context, actor User, request OAuthAuthorizeRequest) (OAuthConsent, error) {
	if err := requireInteractiveUser(actor); err != nil {
		return OAuthConsent{}, err
	}
	app, _, err := s.prepareConsent(ctx, request)
	return app, err
}

func (s *OAuthService) ConfirmConsent(ctx context.Context, actor User, request OAuthAuthorizeRequest, granted []string, allow bool, auditContext audit.RequestContext) (OAuthConsentResult, error) {
	if err := requireInteractiveUser(actor); err != nil {
		return OAuthConsentResult{}, err
	}
	consent, appID, err := s.prepareConsent(ctx, request)
	if err != nil {
		return OAuthConsentResult{}, err
	}
	result := OAuthConsentResult{RedirectURI: request.RedirectURI, State: request.State}
	var codeHash []byte
	if allow {
		granted, err = normalizeOAuthScopes(granted)
		if err != nil {
			return OAuthConsentResult{}, err
		}
		for _, scope := range granted {
			if !slices.Contains(consent.Scopes, scope) {
				return OAuthConsentResult{}, ErrOAuthInvalidScope
			}
		}
		result.Code, codeHash, err = newPrefixedToken(oauthCodePrefix)
		if err != nil {
			return OAuthConsentResult{}, err
		}
	}
	expiresAt := s.now().Add(OAuthCodeLifetime)
	if err := s.store.RecordOAuthConsent(ctx, actor, appID, request, granted, codeHash, expiresAt, auditContext); err != nil {
		return OAuthConsentResult{}, err
	}
	if !allow {
		return result, ErrOAuthConsentDenied
	}
	return result, nil
}

func (s *OAuthService) prepareConsent(ctx context.Context, request OAuthAuthorizeRequest) (OAuthConsent, string, error) {
	if len(request.State) > 512 || strings.TrimSpace(request.State) == "" || strings.ContainsRune(request.State, 0) {
		return OAuthConsent{}, "", ErrOAuthInvalidState
	}
	if request.ResponseType != "code" {
		return OAuthConsent{}, "", ErrOAuthInvalidRequest
	}
	app, id, _, err := s.store.FindOAuthApp(ctx, request.ClientID)
	if err != nil {
		return OAuthConsent{}, "", err
	}
	if !slices.Contains(app.CallbackURLs, request.RedirectURI) {
		return OAuthConsent{}, "", ErrOAuthInvalidRedirect
	}
	if app.Public || request.Challenge != "" || request.ChallengeType != "" {
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(request.Challenge)
		if request.ChallengeType != "S256" || len(request.Challenge) != 43 || err != nil || len(decoded) != sha256.Size {
			return OAuthConsent{}, "", ErrOAuthPKCERequired
		}
	}
	requested := request.Scope
	if requested == nil {
		requested = app.RequestedScopes
	}
	requested, err = normalizeOAuthScopes(requested)
	if err != nil {
		return OAuthConsent{}, "", err
	}
	for _, scope := range requested {
		if !slices.Contains(app.RequestedScopes, scope) {
			return OAuthConsent{}, "", ErrOAuthInvalidScope
		}
	}
	return OAuthConsent{App: app, Scopes: requested}, id, nil
}

func (s *OAuthService) ExchangeCode(ctx context.Context, input OAuthCodeExchange, request audit.RequestContext) (OAuthTokenPair, error) {
	appID, err := s.authenticateClient(ctx, input.Client)
	if err != nil {
		return OAuthTokenPair{}, err
	}
	if !hasTokenShape(input.Code, oauthCodePrefix) {
		return OAuthTokenPair{}, ErrOAuthInvalidGrant
	}
	now := s.now().UTC()
	pair, record, err := newOAuthTokenPair(now)
	if err != nil {
		return OAuthTokenPair{}, err
	}
	pair.Scopes, err = s.store.ExchangeOAuthCode(ctx, appID, input, now, record, request)
	if err != nil {
		return OAuthTokenPair{}, err
	}
	return pair, nil
}

func (s *OAuthService) Refresh(ctx context.Context, client OAuthClient, raw string, request audit.RequestContext) (OAuthTokenPair, error) {
	appID, err := s.authenticateClient(ctx, client)
	if err != nil {
		return OAuthTokenPair{}, err
	}
	if !hasTokenShape(raw, oauthRefreshPrefix) {
		return OAuthTokenPair{}, ErrOAuthInvalidGrant
	}
	now := s.now().UTC()
	pair, record, err := newOAuthTokenPair(now)
	if err != nil {
		return OAuthTokenPair{}, err
	}
	pair.Scopes, err = s.store.RefreshOAuthToken(ctx, appID, HashToken(raw), now, record, request)
	if err != nil {
		return OAuthTokenPair{}, err
	}
	return pair, nil
}

func (s *OAuthService) RevokeToken(ctx context.Context, client OAuthClient, raw string, request audit.RequestContext) error {
	appID, err := s.authenticateClient(ctx, client)
	if err != nil {
		return err
	}
	if !hasTokenShape(raw, oauthAccessPrefix) && !hasTokenShape(raw, oauthRefreshPrefix) {
		return nil
	}
	return s.store.RevokeOAuthToken(ctx, appID, HashToken(raw), request)
}

func (s *OAuthService) resolveAccessToken(ctx context.Context, raw string) (User, error) {
	if !hasTokenShape(raw, oauthAccessPrefix) {
		return User{}, ErrInvalidToken
	}
	return s.store.ResolveOAuthToken(ctx, HashToken(raw), s.now())
}

func (s *OAuthService) ListAuthorizedApps(ctx context.Context, actor User) ([]AuthorizedOAuthApp, error) {
	if err := requireInteractiveUser(actor); err != nil {
		return nil, err
	}
	return s.store.ListOAuthAuthorizations(ctx, actor.ID, "", "")
}

func (s *OAuthService) RevokeAuthorizedApp(ctx context.Context, actor User, clientID string, request audit.RequestContext) error {
	if err := requireInteractiveUser(actor); err != nil {
		return err
	}
	return s.store.RevokeOAuthAuthorization(ctx, actor, clientID, request)
}

func (s *OAuthService) OrganizationAccessReview(ctx context.Context, actor User, orgLogin string) ([]AuthorizedOAuthApp, error) {
	if err := requireInteractiveUser(actor); err != nil {
		return nil, err
	}
	return s.store.ListOAuthAuthorizations(ctx, "", FoldName(orgLogin), actor.ID)
}

func (s *OAuthService) authenticateClient(ctx context.Context, client OAuthClient) (string, error) {
	app, id, digest, err := s.store.FindOAuthApp(ctx, client.ID)
	if errors.Is(err, ErrOAuthAppNotFound) {
		return "", ErrOAuthInvalidClient
	}
	if err != nil {
		return "", err
	}
	if app.Public {
		if client.Secret != "" {
			return "", ErrOAuthInvalidClient
		}
	} else if ValidateTokenShape(client.Secret) != nil || !DigestsMatch(HashToken(client.Secret), digest) {
		return "", ErrOAuthInvalidClient
	}
	return id, nil
}

func validAppURL(raw string, callback bool) bool {
	if len(raw) > 2048 || strings.ContainsAny(raw, "\\ \t\r\n#") {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return false
	}
	if !callback {
		return true
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	return err == nil && !query.Has("state") && !query.Has("code") && !query.Has("error") && !query.Has("error_description")
}

func normalizeOAuthScopes(input []string) ([]string, error) {
	if len(input) > len(ScopeSet) {
		return nil, ErrOAuthInvalidScope
	}
	scopes := make([]string, 0, len(input))
	for _, scope := range input {
		if !validScope(scope) {
			return nil, ErrOAuthInvalidScope
		}
		if !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	sortScopes(scopes)
	return scopes, nil
}

func validateOAuthVerifier(challenge, verifier string) error {
	if challenge == "" {
		return nil
	}
	if len(verifier) < 43 || len(verifier) > 128 {
		return ErrOAuthPKCEMismatch
	}
	for _, c := range verifier {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("-._~", c)) {
			return ErrOAuthPKCEMismatch
		}
	}
	digest := sha256.Sum256([]byte(verifier))
	if !DigestsMatch([]byte(base64.RawURLEncoding.EncodeToString(digest[:])), []byte(challenge)) {
		return ErrOAuthPKCEMismatch
	}
	return nil
}

func requireInteractiveUser(actor User) error {
	if actor.ID == "" || actor.Status == StatusDisabled || actor.TokenCredential != nil || actor.MachineOrganizationID != "" {
		return ErrInteractiveRequired
	}
	return nil
}

func newPrefixedToken(prefix string) (string, []byte, error) {
	value, _, err := NewToken()
	if err != nil {
		return "", nil, err
	}
	value = prefix + value
	return value, HashToken(value), nil
}

func hasTokenShape(value, prefix string) bool {
	return strings.HasPrefix(value, prefix) && ValidateTokenShape(strings.TrimPrefix(value, prefix)) == nil
}
