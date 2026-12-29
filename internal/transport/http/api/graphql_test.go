package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/issues"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type graphqlAccounts struct{ user identity.User }

func (a graphqlAccounts) Login(context.Context, identity.LoginInput) (identity.Credentials, error) {
	return identity.Credentials{}, identity.ErrInvalidCredentials
}
func (a graphqlAccounts) ResolveSession(_ context.Context, token string) (identity.User, identity.Session, []byte, error) {
	if token != "good" {
		return identity.User{}, identity.Session{}, nil, identity.ErrInvalidToken
	}
	return a.user, identity.Session{}, nil, nil
}
func (a graphqlAccounts) Logout(context.Context, string) error { return nil }
func (a graphqlAccounts) CreateInvitation(context.Context, identity.CreateInvitationInput) (identity.Invitation, string, error) {
	return identity.Invitation{}, "", identity.ErrNotAdmin
}
func (a graphqlAccounts) AcceptInvitation(context.Context, identity.AcceptInvitationInput) (identity.User, error) {
	return identity.User{}, identity.ErrInvalidToken
}

type graphqlOwners struct{ user identity.User }

func (o graphqlOwners) OwnerByUsername(context.Context, string) (identity.User, error) {
	return o.user, nil
}
func (o graphqlOwners) AccountByID(context.Context, string) (identity.User, error) {
	return o.user, nil
}

type graphqlRepositories struct {
	row     repository.Repository
	resolve int
	list    int
	allowed string
}

func (r *graphqlRepositories) Create(context.Context, repository.CreateInput) (repository.Repository, error) {
	return r.row, nil
}
func (r *graphqlRepositories) Resolve(_ context.Context, viewer repository.Principal, _, _ string) (repository.Repository, repository.Level, error) {
	r.resolve++
	if viewer.UserID != r.allowed {
		return repository.Repository{}, repository.LevelNone, repository.ErrNotFound
	}
	return r.row, repository.LevelRead, nil
}
func (r *graphqlRepositories) List(context.Context, repository.ListQuery) (repository.Page, error) {
	r.list++
	return repository.Page{Repositories: []repository.Repository{r.row}}, nil
}
func (r *graphqlRepositories) UpdateSettings(context.Context, repository.UpdateSettingsInput) (repository.Repository, error) {
	return r.row, nil
}
func (r *graphqlRepositories) GrantAccess(context.Context, repository.GrantInput) (bool, error) {
	return true, nil
}
func (r *graphqlRepositories) RevokeAccess(context.Context, repository.RevokeInput) error { return nil }
func (r *graphqlRepositories) Collaborators(context.Context, repository.Principal, string) ([]repository.Collaborator, error) {
	return nil, nil
}

type graphqlIssues struct{ calls int }

func (s *graphqlIssues) Transfer(context.Context, issues.TransferInput) (issues.Transfer, error) {
	return issues.Transfer{}, nil
}
func (s *graphqlIssues) Moved(context.Context, issues.GetInput) (issues.Transfer, error) {
	return issues.Transfer{}, nil
}
func (s *graphqlIssues) Create(context.Context, issues.CreateInput) (issues.Issue, error) {
	return issues.Issue{}, nil
}
func (s *graphqlIssues) Get(_ context.Context, input issues.GetInput) (issues.Issue, error) {
	s.calls++
	return issues.Issue{ID: "issue-1", RepositoryID: input.RepositoryID, Number: input.Number, Title: "hello", State: issues.StateOpen, CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(1, 0).UTC()}, nil
}
func (s *graphqlIssues) Timeline(context.Context, issues.TimelineInput) (issues.TimelinePage, error) {
	return issues.TimelinePage{}, nil
}
func (s *graphqlIssues) List(context.Context, issues.ListInput) (issues.Page, error) {
	return issues.Page{}, nil
}
func (s *graphqlIssues) Edit(context.Context, issues.EditInput) (issues.Issue, error) {
	return issues.Issue{}, nil
}
func (s *graphqlIssues) Close(context.Context, issues.CloseInput) (issues.Issue, error) {
	return issues.Issue{}, nil
}
func (s *graphqlIssues) Reopen(context.Context, issues.ReopenInput) (issues.Issue, error) {
	return issues.Issue{}, nil
}
func (s *graphqlIssues) Delete(context.Context, issues.DeleteInput) error { return nil }

func graphqlTestHandler(repos *graphqlRepositories, config GraphQLConfig) *GraphQLHandler {
	user := identity.User{ID: "user-1", Username: "alice", Email: "alice@example.invalid", Status: identity.StatusActive, CreatedAt: time.Unix(0, 0).UTC()}
	return NewGraphQLHandler(GraphQLServices{
		Accounts: graphqlAccounts{user: user}, Owners: graphqlOwners{user: user}, Repositories: repos,
	}, config)
}

func graphqlRequest(t *testing.T, handler http.Handler, query, cookie string) (int, map[string]any) {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/graphql", strings.NewReader(`{"query":`+mustJSONString(t, query)+`}`))
	if cookie != "" {
		request.AddCookie(&http.Cookie{Name: SessionCookie, Value: cookie})
	}
	handler.ServeHTTP(recorder, request)
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode GraphQL response: %v (%s)", err, recorder.Body.String())
	}
	return recorder.Code, body
}

func mustJSONString(t *testing.T, value string) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestGraphQLPrivateRepositoryIsNullForUnreadableCaller(t *testing.T) {
	repos := &graphqlRepositories{row: repository.Repository{ID: "repo-1", Name: "private", Visibility: repository.VisibilityPrivate}, allowed: "user-1"}
	status, body := graphqlRequest(t, graphqlTestHandler(repos, DefaultGraphQLConfig()), `{ repository(owner:"alice", name:"private") { name } }`, "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	data := body["data"].(map[string]any)
	if data["repository"] != nil {
		t.Fatalf("private repository node = %#v, want null", data["repository"])
	}
}

func TestGraphQLAuthorizedRepositoryAndIssueUseServices(t *testing.T) {
	repos := &graphqlRepositories{row: repository.Repository{ID: "repo-1", Name: "private", Visibility: repository.VisibilityPrivate}, allowed: "user-1"}
	issuesService := &graphqlIssues{}
	handler := NewGraphQLHandler(GraphQLServices{
		Accounts: graphqlAccounts{user: identity.User{ID: "user-1", Username: "alice", Status: identity.StatusActive}},
		Owners:   graphqlOwners{user: identity.User{ID: "owner-1", Username: "alice"}}, Repositories: repos, Issues: issuesService,
	}, DefaultGraphQLConfig())
	status, body := graphqlRequest(t, handler, `{ repository(owner:"alice", name:"private") { name issues(first:1) { nodes { number title } pageInfo { hasNextPage } } } }`, "good")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if repos.resolve != 1 {
		t.Fatalf("repository resolve calls = %d, want 1", repos.resolve)
	}
	data := body["data"].(map[string]any)
	repositoryData := data["repository"].(map[string]any)
	if repositoryData["name"] != "private" {
		t.Fatalf("repository name = %#v", repositoryData["name"])
	}
}

func TestGraphQLComplexityRejectedBeforeResolver(t *testing.T) {
	repos := &graphqlRepositories{row: repository.Repository{ID: "repo-1", Name: "private"}, allowed: "user-1"}
	config := DefaultGraphQLConfig()
	config.MaxComplexity = 2
	status, body := graphqlRequest(t, graphqlTestHandler(repos, config), `{ repository(owner:"alice", name:"private") { name description } }`, "good")
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", status)
	}
	if repos.resolve != 0 {
		t.Fatalf("resolver ran %d times after complexity rejection", repos.resolve)
	}
	if body["errors"] == nil {
		t.Fatal("complexity rejection has no errors")
	}
}

func TestGraphQLIntrospectionIsRefusedByDefault(t *testing.T) {
	repos := &graphqlRepositories{allowed: "user-1"}
	status, body := graphqlRequest(t, graphqlTestHandler(repos, DefaultGraphQLConfig()), `{ __schema { queryType { name } } }`, "")
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", status)
	}
	if body["errors"] == nil {
		t.Fatal("introspection refusal has no errors")
	}
}

func TestProductionGraphQLConfigDisablesIntrospection(t *testing.T) {
	if config := NewGraphQLConfig(true); config.AllowIntrospection {
		t.Fatal("production GraphQL config enables introspection by default")
	}
}

func TestGraphQLPersistedQuery(t *testing.T) {
	repos := &graphqlRepositories{row: repository.Repository{ID: "repo-1", Name: "public"}, allowed: "user-1"}
	handler := graphqlTestHandler(repos, DefaultGraphQLConfig())
	query := `{ viewer { login } }`
	digest := sha256Hex(query)
	if err := handler.RegisterPersistedQuery(digest, query); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/graphql", strings.NewReader(`{"extensions":{"persistedQuery":{"version":1,"sha256Hash":"`+digest+`"}}}`))
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
}

func sha256Hex(value string) string {
	// Keep this helper local to the test so the assertion is independent of the
	// handler's internal map representation.
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
