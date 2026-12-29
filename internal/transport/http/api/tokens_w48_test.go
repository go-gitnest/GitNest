package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/transport/http/api"
)

type tokenAccountStub struct {
	*fakeAccounts
	user    identity.User
	manager *tokenManagerStub
}

func (s tokenAccountStub) ResolveToken(context.Context, string) (identity.User, identity.Token, error) {
	if s.manager != nil && s.manager.revoked {
		return identity.User{}, identity.Token{}, identity.ErrInvalidToken
	}
	return s.user, identity.Token{Kind: identity.TokenKindClassic, Scopes: []string{identity.ScopeRepo}}, nil
}

type tokenManagerStub struct {
	created identity.CreateTokenInput
	item    identity.Token
	revoked bool
}

func (s *tokenManagerStub) CreateToken(_ context.Context, input identity.CreateTokenInput) (identity.CreatedToken, error) {
	s.created = input
	return identity.CreatedToken{Token: s.item, Value: "issued-once-value"}, nil
}
func (s *tokenManagerStub) ListTokens(context.Context, string) ([]identity.Token, error) {
	return []identity.Token{s.item}, nil
}
func (s *tokenManagerStub) RevokeToken(context.Context, string, string) (bool, error) {
	s.revoked = true
	return true, nil
}

func TestW48TokenAPIAcceptsTokenAuthorizationAndNeverListsTheValue(t *testing.T) {
	user, _, _ := session("csrf")
	manager := &tokenManagerStub{item: identity.Token{
		ID: "token-id", UserID: user.ID, Name: "ci", Prefix: "abc123456789",
		Kind: identity.TokenKindClassic, Scopes: []string{identity.ScopeRepo},
		CreatedAt: time.Unix(0, 0).UTC(),
	}}
	accounts := tokenAccountStub{fakeAccounts: &fakeAccounts{resolve: func(context.Context, string) (identity.User, identity.Session, []byte, error) {
		return identity.User{}, identity.Session{}, nil, identity.ErrInvalidToken
	}}, user: user, manager: manager}
	mux := http.NewServeMux()
	api.RegisterTokens(mux, accounts, manager)

	request := httptest.NewRequest(http.MethodPost, "/api/v1/user/tokens", strings.NewReader(`{"name":"ci","kind":"classic","scopes":["workflow"]}`))
	request.Header.Set("Authorization", "token presented-token")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body %q", response.Code, response.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created["token"] != "issued-once-value" {
		t.Fatalf("creation response token = %v", created["token"])
	}
	if manager.created.Kind != identity.TokenKindClassic || len(manager.created.Scopes) != 1 || manager.created.Scopes[0] != identity.ScopeWorkflow {
		t.Fatalf("creation input = %+v", manager.created)
	}

	request = httptest.NewRequest(http.MethodGet, "/api/v1/user/tokens", nil)
	request.Header.Set("Authorization", "Bearer presented-token")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), "issued-once-value") {
		t.Fatalf("metadata list = %d %q", response.Code, response.Body.String())
	}
	request = httptest.NewRequest(http.MethodDelete, "/api/v1/user/tokens/token-id", nil)
	request.Header.Set("Authorization", "Bearer presented-token")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("revoke status = %d, body %q", response.Code, response.Body.String())
	}
	request = httptest.NewRequest(http.MethodGet, "/api/v1/user/tokens", nil)
	request.Header.Set("Authorization", "Bearer presented-token")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("request after revocation = %d, want 401", response.Code)
	}
}
