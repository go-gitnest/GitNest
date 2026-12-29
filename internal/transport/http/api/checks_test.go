package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/go-gitnest/GitNest/internal/transport/http/api"
)

func TestCheckRunIngestion(t *testing.T) {
	const (
		path = "/api/v1/repos/alice/private-repo/pulls/17/check-runs"
		head = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		body = `{"name":"build","head_oid":"` + head + `","status":"completed","conclusion":"success","details_url":"https://example.com/build","required":true}`
	)
	alice := identity.User{ID: "alice-id", Username: "alice", Status: identity.StatusActive}
	owners := &fakeOwners{users: map[string]identity.User{"alice": alice}}
	accounts := &fakeAccounts{resolve: func(_ context.Context, token string) (identity.User, identity.Session, []byte, error) {
		if token != "session-token" {
			return identity.User{}, identity.Session{}, nil, identity.ErrInvalidToken
		}
		return alice, identity.Session{ID: "session"}, identity.HashToken(csrfTokenValue), nil
	}}
	for _, tc := range []struct {
		name       string
		credential string
		csrf       string
		level      repository.Level
		serviceErr error
		wantStatus int
		wantCall   bool
	}{
		{"authenticated", "session-token", csrfTokenValue, repository.LevelAdmin, nil, http.StatusNoContent, true},
		{"missing session", "", "", repository.LevelAdmin, nil, http.StatusUnauthorized, false},
		{"invalid session", "bad", csrfTokenValue, repository.LevelAdmin, nil, http.StatusUnauthorized, false},
		{"missing CSRF", "session-token", "", repository.LevelAdmin, nil, http.StatusForbidden, false},
		{"hidden repository", "session-token", csrfTokenValue, repository.LevelNone, nil, http.StatusNotFound, false},
		{"denied by service", "session-token", csrfTokenValue, repository.LevelRead, pullrequest.ErrForbidden, http.StatusForbidden, true},
		{"missing pull request", "session-token", csrfTokenValue, repository.LevelAdmin, pullrequest.ErrNotFound, http.StatusNotFound, true},
		{"stale head", "session-token", csrfTokenValue, repository.LevelAdmin, pullrequest.ErrHeadRefMoved, http.StatusConflict, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repos := newFakeRepositories()
			repos.add(repository.Repository{ID: "repo-id", Name: "private-repo", OwnerID: alice.ID, Visibility: repository.VisibilityPrivate}, tc.level)
			service := &fakeCheckRunService{err: tc.serviceErr}
			mux := http.NewServeMux()
			api.RegisterCheckRuns(mux, accounts, owners, repos, service)
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			if tc.credential != "" {
				req.Header.Set("Authorization", "Bearer "+tc.credential)
			}
			req.Header.Set(api.CSRFTokenHeader, tc.csrf)
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, req)
			if response.Code != tc.wantStatus || (service.received != nil) != tc.wantCall {
				t.Fatalf("status = %d, body = %q, service input = %+v", response.Code, response.Body.String(), service.received)
			}
			if tc.wantStatus == http.StatusNotFound && response.Body.String() != "{\"message\":\"not found\"}\n" {
				t.Fatalf("not-found response = %q", response.Body.String())
			}
			if tc.wantStatus == http.StatusNoContent {
				input := service.received
				if input.Actor.UserID != alice.ID || input.RepositoryID != "repo-id" || input.Number != 17 ||
					input.HeadOID != head || input.Name != "build" || input.Status != pullrequest.CheckStatusCompleted ||
					input.Conclusion != pullrequest.CheckConclusionSuccess || !input.Required || input.DetailsURL != "https://example.com/build" {
					t.Fatalf("service input = %+v", input)
				}
			}
		})
	}
}

type fakeCheckRunService struct {
	pullrequest.CheckRunService
	received *pullrequest.SubmitCheckRunInput
	err      error
}

func (f *fakeCheckRunService) SubmitCheckRun(_ context.Context, input pullrequest.SubmitCheckRunInput) (pullrequest.CheckRun, error) {
	f.received = &input
	return pullrequest.CheckRun{}, f.err
}
