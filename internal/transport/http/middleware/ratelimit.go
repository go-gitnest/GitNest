package middleware

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/platform/ratelimit"
)

type RateLimitClassifier func(*http.Request) (credential string, class ratelimit.Class)

type rateLimitError struct {
	Message          string                `json:"message"`
	Errors           []rateLimitFieldError `json:"errors,omitempty"`
	DocumentationURL string                `json:"documentation_url"`
}

type rateLimitFieldError struct {
	Resource string `json:"resource"`
	Code     string `json:"code"`
	Message  string `json:"message"`
}

// RateLimit draws from the shared credential and source buckets.  A nil
// classifier uses the presence of an Authorization header to distinguish the
// anonymous and authenticated defaults.
func RateLimit(service *ratelimit.Service, classify RateLimitClassifier, next http.Handler) http.Handler {
	if service == nil {
		return next
	}
	if classify == nil {
		classify = func(r *http.Request) (string, ratelimit.Class) {
			value := credentialFromHeader(r.Header.Get("Authorization"))
			if value == "" {
				if cookie, err := r.Cookie("gitnest_session"); err == nil {
					value = strings.TrimSpace(cookie.Value)
				}
			}
			if value == "" {
				return "", ratelimit.Unauthenticated
			}
			if identity.IsInstallationAccessToken(value) {
				return value, ratelimit.AppInstallation
			}
			return value, ratelimit.Authenticated
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		credential, class := classify(r)
		// Service.Check hashes the credential before it becomes a bucket key.
		// The raw value stays inside this call and is never logged or persisted.
		decision, err := service.Check(r.Context(), credential, ratelimit.RequestSource(r), class)
		if err != nil {
			// A limiter outage must not disclose SQL or driver details. The
			// request is rejected as a temporary service failure.
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(rateLimitError{
				Message: "rate limiting is temporarily unavailable", DocumentationURL: "/docs/reference/api",
			})
			return
		}
		decision.ApplyHeaders(w.Header(), time.Now().UTC())
		if !decision.Allowed {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(rateLimitError{
				Message: "rate limit exceeded",
				Errors: []rateLimitFieldError{{
					Resource: "rate_limit", Code: "rate_limit", Message: "rate limit exceeded",
				}},
				DocumentationURL: "/docs/reference/api",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func credentialFromHeader(header string) string {
	trimmed := strings.TrimSpace(header)
	scheme, rest, found := strings.Cut(trimmed, " ")
	if !found {
		return ""
	}
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(scheme) {
	case "bearer", "token":
		return rest
	case "basic":
		raw, err := base64.StdEncoding.DecodeString(rest)
		if err != nil {
			return ""
		}
		user, password, found := strings.Cut(string(raw), ":")
		if found && password != "" {
			return password
		}
		return user
	default:
		return ""
	}
}
