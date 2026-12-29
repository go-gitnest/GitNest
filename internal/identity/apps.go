package identity

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/permission"
	"github.com/google/uuid"
)

const (
	AppJWTLifetime            = 10 * time.Minute
	InstallationTokenLifetime = time.Hour
	installationTokenPrefix   = "gn_iat_"
	maxInstallationRepos      = 1000
)

var (
	ErrAppNotFound              = errors.New("app not found")
	ErrAppSlugTaken             = errors.New("app slug is already taken")
	ErrAppForbidden             = errors.New("you must own this account or organization")
	ErrAppInvalidRequest        = errors.New("invalid GitHub App request")
	ErrAppJWTInvalid            = errors.New("app JWT is invalid")
	ErrAppJWTExpired            = errors.New("app JWT has expired")
	ErrInstallationNotFound     = errors.New("installation not found")
	ErrInstallationAlreadyLive  = errors.New("this app is already installed on the account")
	ErrInstallationSuspended    = errors.New("installation is suspended")
	ErrInstallationTokenExpired = errors.New("installation token has expired")
	ErrInstallationRepository   = errors.New("repository is outside the installation selection")
)

var appSlugPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

type GitHubApp struct {
	ID          int64
	Slug        string
	Name        string
	Description string
	HomepageURL string
	OwnerLogin  string
	OwnerIsOrg  bool
	ClientID    string
	Permissions map[string]string
	CreatedAt   time.Time
}

type GitHubAppRegistration struct {
	Slug         string
	Name         string
	Description  string
	HomepageURL  string
	Organization string
	Permissions  map[string]string
}

type CreatedGitHubApp struct {
	App          GitHubApp
	ClientSecret string
	PrivateKey   string
}

// AppAuthentication can only be constructed by verifying a JWT. Installation
// tokens never enter this credential path.
type AppAuthentication struct {
	app       GitHubApp
	appID     string
	expiresAt time.Time
}

func (a AppAuthentication) App() GitHubApp { return a.app }

// InternalID identifies the app that authenticated this request.
func (a AppAuthentication) InternalID() string { return a.appID }

type Installation struct {
	ID              int64
	AppID           int64
	TargetLogin     string
	TargetIsOrg     bool
	RepositoryNames []string
	CreatedAt       time.Time
	SuspendedAt     *time.Time
}

type InstallAppInput struct {
	AppSlug         string
	Organization    string
	RepositoryNames []string
}

type InstallationChange string

const (
	InstallationSuspend     InstallationChange = "suspend"
	InstallationUnsuspend   InstallationChange = "unsuspend"
	InstallationUninstall   InstallationChange = "uninstall"
	InstallationSelectRepos InstallationChange = "installation_repositories"
)

type InstallationToken struct {
	Token       string
	ExpiresAt   time.Time
	Permissions map[string]string
}

// InstallationCredential carries the current installation grant and the
// token's repository selection, without any account identity or secret.
type InstallationCredential struct {
	InstallationID int64
	AppID          string
	AppSlug        string
	OwnerUserID    string
	OwnerLogin     string
	OrganizationID string
	RepositoryIDs  []string
	Permissions    map[string]string
}

type AppService struct {
	store *PostgresStore
	now   func() time.Time
}

func NewAppService(store *PostgresStore) *AppService {
	return &AppService{store: store, now: time.Now}
}

// WithClock supplies the clock used for JWT and installation token lifetimes.
func (s *AppService) WithClock(now func() time.Time) *AppService {
	if now != nil {
		s.now = now
	}
	return s
}

func (s *AppService) Register(ctx context.Context, actor User, input GitHubAppRegistration, request audit.RequestContext) (CreatedGitHubApp, error) {
	if err := requireInteractiveUser(actor); err != nil {
		return CreatedGitHubApp{}, err
	}
	name := strings.TrimSpace(input.Name)
	slug := strings.ToLower(strings.TrimSpace(input.Slug))
	if slug == "" {
		slug = strings.Join(strings.Fields(strings.ToLower(name)), "-")
	}
	if len(slug) > 100 || !appSlugPattern.MatchString(slug) || name == "" || len(name) > 255 ||
		strings.ContainsRune(name, 0) || len(input.Description) > 4096 || strings.ContainsRune(input.Description, 0) ||
		!validAppURL(input.HomepageURL, false) {
		return CreatedGitHubApp{}, ErrAppInvalidRequest
	}
	permissions := map[string]string{permission.Metadata: "read"}
	for resource, level := range input.Permissions {
		resource = permission.Resource(resource)
		if existing, ok := permissions[resource]; (ok && existing != level) || !permission.Valid(resource, level) {
			return CreatedGitHubApp{}, ErrAppInvalidRequest
		}
		permissions[resource] = level
	}
	clientID, _, err := newPrefixedToken("gn_app_")
	if err != nil {
		return CreatedGitHubApp{}, err
	}
	secret, digest, err := NewToken()
	if err != nil {
		return CreatedGitHubApp{}, err
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return CreatedGitHubApp{}, err
	}
	app := GitHubApp{Slug: slug, Name: name, Description: input.Description, HomepageURL: input.HomepageURL,
		ClientID: clientID, Permissions: permissions}
	app, err = s.store.RegisterGitHubApp(ctx, actor, input.Organization, app, digest, x509.MarshalPKCS1PublicKey(&key.PublicKey), request)
	if err != nil {
		return CreatedGitHubApp{}, err
	}
	privateKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return CreatedGitHubApp{App: app, ClientSecret: secret, PrivateKey: string(privateKey)}, nil
}

func (s *AppService) PublicApp(ctx context.Context, slug string) (GitHubApp, error) {
	app, _, _, err := s.store.FindGitHubApp(ctx, strings.ToLower(slug), "")
	return app, err
}

func (s *AppService) Authenticate(ctx context.Context, jwt string) (AppAuthentication, error) {
	issuer, expires, signingInput, signature, err := readAppJWT(jwt, s.now())
	if err != nil {
		return AppAuthentication{}, err
	}
	app, id, encodedKey, err := s.store.FindGitHubApp(ctx, "", issuer)
	if errors.Is(err, ErrAppNotFound) {
		return AppAuthentication{}, ErrAppJWTInvalid
	}
	if err != nil {
		return AppAuthentication{}, err
	}
	key, err := x509.ParsePKCS1PublicKey(encodedKey)
	if err != nil || verifyAppJWT(key, signingInput, signature) != nil {
		return AppAuthentication{}, ErrAppJWTInvalid
	}
	return AppAuthentication{app: app, appID: id, expiresAt: expires}, nil
}

func (s *AppService) Install(ctx context.Context, actor User, input InstallAppInput, request audit.RequestContext) (Installation, error) {
	if err := requireInteractiveUser(actor); err != nil {
		return Installation{}, err
	}
	if err := validateInstallationRepositories(input.RepositoryNames); err != nil {
		return Installation{}, err
	}
	app, appID, _, err := s.store.FindGitHubApp(ctx, strings.ToLower(input.AppSlug), "")
	if err != nil {
		return Installation{}, err
	}
	return s.store.InstallGitHubApp(ctx, actor, appID, app.ID, input, request)
}

func (s *AppService) ListInstallations(ctx context.Context, app AppAuthentication) ([]Installation, error) {
	if err := s.requireApp(app); err != nil {
		return nil, err
	}
	return s.store.ListAppInstallations(ctx, app.appID)
}

func (s *AppService) GetInstallation(ctx context.Context, app AppAuthentication, id int64) (Installation, error) {
	if err := s.requireApp(app); err != nil {
		return Installation{}, err
	}
	result, err := s.store.FindInstallation(ctx, id)
	if err != nil {
		return Installation{}, err
	}
	if result.appID != app.appID {
		return Installation{}, ErrInstallationNotFound
	}
	return result.Installation, nil
}

func (s *AppService) ManageInstallation(ctx context.Context, actor User, app AppAuthentication, id int64, change InstallationChange, names []string, request audit.RequestContext) (Installation, error) {
	switch change {
	case InstallationSelectRepos:
		if app.appID != "" {
			return Installation{}, ErrAppForbidden
		}
		if err := requireInteractiveUser(actor); err != nil {
			return Installation{}, err
		}
		if err := validateInstallationRepositories(names); err != nil {
			return Installation{}, err
		}
	case InstallationSuspend, InstallationUnsuspend, InstallationUninstall:
		if app.appID != "" {
			if err := s.requireApp(app); err != nil {
				return Installation{}, err
			}
		} else if err := requireInteractiveUser(actor); err != nil {
			return Installation{}, err
		}
	default:
		return Installation{}, ErrAppInvalidRequest
	}
	return s.store.ManageInstallation(ctx, actor, app.appID, id, change, names, request)
}

func (s *AppService) MintInstallationToken(ctx context.Context, app AppAuthentication, installationID int64, selected []string, request audit.RequestContext) (InstallationToken, error) {
	if err := s.requireApp(app); err != nil {
		return InstallationToken{}, err
	}
	if len(selected) > maxInstallationRepos {
		return InstallationToken{}, ErrAppInvalidRequest
	}
	for _, id := range selected {
		if _, err := uuid.Parse(id); err != nil {
			return InstallationToken{}, ErrInstallationRepository
		}
	}
	value, digest, err := newPrefixedToken(installationTokenPrefix)
	if err != nil {
		return InstallationToken{}, err
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	expiry := now.Add(InstallationTokenLifetime)
	permissions, err := s.store.MintInstallationToken(ctx, app.appID, installationID, selected, digest, now, expiry, request)
	if err != nil {
		return InstallationToken{}, err
	}
	return InstallationToken{Token: value, ExpiresAt: expiry, Permissions: permissions}, nil
}

func (s *AppService) ResolveInstallationToken(ctx context.Context, value string) (InstallationCredential, error) {
	if !hasTokenShape(value, installationTokenPrefix) {
		return InstallationCredential{}, ErrInvalidToken
	}
	return s.store.ResolveInstallationToken(ctx, HashToken(value), s.now())
}

func (s *AppService) RevokeInstallationToken(ctx context.Context, value string, request audit.RequestContext) error {
	if !hasTokenShape(value, installationTokenPrefix) {
		return ErrInvalidToken
	}
	return s.store.RevokeInstallationToken(ctx, HashToken(value), s.now(), request)
}

func (s *AppService) requireApp(app AppAuthentication) error {
	if app.appID == "" {
		return ErrAppJWTInvalid
	}
	if !app.expiresAt.After(s.now()) {
		return ErrAppJWTExpired
	}
	return nil
}

func validateInstallationRepositories(names []string) error {
	if len(names) == 0 || len(names) > maxInstallationRepos {
		return ErrInstallationRepository
	}
	for _, name := range names {
		if len(name) > 100 || strings.TrimSpace(name) == "" || strings.ContainsRune(name, 0) {
			return ErrInstallationRepository
		}
	}
	return nil
}

func readAppJWT(raw string, now time.Time) (string, time.Time, string, []byte, error) {
	invalid := func(err error) (string, time.Time, string, []byte, error) { return "", time.Time{}, "", nil, err }
	if len(raw) > 8192 {
		return invalid(ErrAppJWTInvalid)
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return invalid(ErrAppJWTInvalid)
	}
	header, err := base64.RawURLEncoding.Strict().DecodeString(parts[0])
	if err != nil {
		return invalid(ErrAppJWTInvalid)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(header, &fields); err != nil || string(fields["alg"]) != `"RS256"` ||
		fields["crit"] != nil || fields["jwk"] != nil || fields["jku"] != nil {
		return invalid(ErrAppJWTInvalid)
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(parts[1])
	if err != nil {
		return invalid(ErrAppJWTInvalid)
	}
	var claims struct {
		Issuer    json.RawMessage `json:"iss"`
		IssuedAt  int64           `json:"iat"`
		Expires   int64           `json:"exp"`
		NotBefore *int64          `json:"nbf"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.IssuedAt <= 0 || claims.Expires <= claims.IssuedAt {
		return invalid(ErrAppJWTInvalid)
	}
	var issuer string
	if err := json.Unmarshal(claims.Issuer, &issuer); err != nil {
		var number int64
		if err := json.Unmarshal(claims.Issuer, &number); err != nil || number <= 0 {
			return invalid(ErrAppJWTInvalid)
		}
		issuer = strconv.FormatInt(number, 10)
	}
	id, parseErr := strconv.ParseInt(issuer, 10, 64)
	if !(parseErr == nil && id > 0 && issuer == strconv.FormatInt(id, 10)) && !hasTokenShape(issuer, "gn_app_") {
		return invalid(ErrAppJWTInvalid)
	}
	expires := time.Unix(claims.Expires, 0)
	if !expires.After(now) {
		return invalid(ErrAppJWTExpired)
	}
	if claims.Expires > now.Add(AppJWTLifetime).Unix() || claims.IssuedAt > now.Unix() ||
		claims.IssuedAt < now.Add(-AppJWTLifetime-time.Minute).Unix() ||
		(claims.NotBefore != nil && *claims.NotBefore > now.Unix()) {
		return invalid(ErrAppJWTInvalid)
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if err != nil || len(signature) != 256 {
		return invalid(ErrAppJWTInvalid)
	}
	return issuer, expires, parts[0] + "." + parts[1], signature, nil
}

func verifyAppJWT(key *rsa.PublicKey, signingInput string, signature []byte) error {
	digest := sha256.Sum256([]byte(signingInput))
	return rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature)
}
