package identity

import (
	"context"
	"strings"
)

// AccessCredential is the result of authenticating an API or Git credential.
// Installation credentials have no user account. App JWTs are resolved only
// by AppService.Authenticate.
type AccessCredential struct {
	User         User
	Installation *InstallationCredential
}

type AccessCredentialResolver interface {
	ResolveAccessCredential(context.Context, string) (AccessCredential, error)
}

func (s *Service) WithAppCredentials(oauth *OAuthService, apps *AppService) *Service {
	s.oauth, s.apps = oauth, apps
	return s
}

func (s *Service) ResolveAccessCredential(ctx context.Context, raw string) (AccessCredential, error) {
	value := strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(value, oauthAccessPrefix):
		if s.oauth == nil {
			return AccessCredential{}, ErrInvalidToken
		}
		user, err := s.oauth.resolveAccessToken(ctx, value)
		return AccessCredential{User: user}, err
	case strings.HasPrefix(value, installationTokenPrefix):
		if s.apps == nil {
			return AccessCredential{}, ErrInvalidToken
		}
		viewer, err := s.apps.ResolveInstallationToken(ctx, value)
		if err != nil {
			return AccessCredential{}, err
		}
		return AccessCredential{Installation: &viewer}, nil
	default:
		user, _, err := s.ResolveToken(ctx, value)
		return AccessCredential{User: user}, err
	}
}

// IsApplicationAccessToken identifies the access-token families that can
// authenticate a resource request, including expired or malformed values.
func IsApplicationAccessToken(value string) bool {
	return strings.HasPrefix(value, oauthAccessPrefix) || strings.HasPrefix(value, installationTokenPrefix)
}

func IsInstallationAccessToken(value string) bool {
	return strings.HasPrefix(value, installationTokenPrefix)
}

// LooksLikeAccessToken is used to choose between the two Basic auth fields.
func LooksLikeAccessToken(value string) bool {
	return ValidateTokenShape(value) == nil || hasTokenShape(value, oauthAccessPrefix) || hasTokenShape(value, installationTokenPrefix)
}
