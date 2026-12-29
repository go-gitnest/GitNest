package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/platform/ratelimit"
)

func TestRateLimitMiddlewareHeadersAndForbiddenResponse(t *testing.T) {
	service := ratelimit.New(ratelimit.Config{Window: time.Minute, Limits: map[ratelimit.Class]int{
		ratelimit.Authenticated: 1,
	}})
	handler := RateLimit(service, nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodGet, "/api/v1/repos/a/r", nil)
	request.Header.Set("Authorization", "Bearer token")
	request.RemoteAddr = "192.0.2.1:1234"
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, request)
	if first.Code != http.StatusNoContent || first.Header().Get("X-RateLimit-Remaining") != "0" || first.Header().Get("X-RateLimit-Used") != "1" {
		t.Fatalf("first response = %d, headers %v", first.Code, first.Header())
	}
	second := httptest.NewRecorder()
	handler.ServeHTTP(second, request)
	if second.Code != http.StatusForbidden || second.Header().Get("Retry-After") == "" || !strings.Contains(second.Body.String(), "rate limit exceeded") {
		t.Fatalf("exhausted response = %d, headers %v, body %q", second.Code, second.Header(), second.Body.String())
	}
}
