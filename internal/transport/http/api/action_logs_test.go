package api_test

import (
	"bufio"
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions"
	"github.com/go-gitnest/GitNest/internal/actions/workflow"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/go-gitnest/GitNest/internal/transport/http/api"
	"github.com/google/uuid"
)

func TestActionLogsReadSearchRangeAndLiveStream(t *testing.T) {
	db := postgrestest.NewSchema(t).Client.DB
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	owner := identity.User{ID: uuid.NewString(), Username: "log-owner", Status: identity.StatusActive}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO users (id, username, username_folded, email, password_hash)
		VALUES ($1, $2, $2, 'log-owner@example.com', 'fixture')`, owner.ID, owner.Username); err != nil {
		t.Fatal(err)
	}
	accounts := &fakeAccounts{resolve: func(_ context.Context, token string) (identity.User, identity.Session, []byte, error) {
		if token != "log-session" {
			return identity.User{}, identity.Session{}, nil, identity.ErrInvalidToken
		}
		return owner, identity.Session{ID: "session"}, nil, nil
	}}
	owners := &fakeOwners{users: map[string]identity.User{owner.Username: owner}}
	repos := repository.NewService(repository.NewPostgresStore(db))
	actor := repository.User(owner.ID, false)
	createRepo := func(name string) repository.Repository {
		t.Helper()
		repo, err := repos.Create(ctx, repository.CreateInput{Actor: actor, OwnerID: owner.ID, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return repo
	}
	repo, other := createRepo("log-repo"), createRepo("other-repo")
	definition, err := workflow.Parse([]byte("on: push\njobs: {build: {runs-on: linux, steps: [{run: echo live}]}}"))
	if err != nil {
		t.Fatal(err)
	}
	definition.Path, definition.CommitSHA = ".github/workflows/ci.yml", "123456789abcdef0"
	if _, err := actions.NewDatabaseService(db).Ingest(ctx, repo.ID, []workflow.Definition{definition}, actions.Event{Name: actions.EventPush, ID: "live"}); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	api.RegisterRepositories(mux, accounts, owners, repos, nil)
	api.RegisterActionLogs(mux, accounts, owners, repos, actions.NewLogService(actions.NewPostgresLogStore(db), repos))
	handler := api.VersionMiddleware(api.ConditionalMiddleware(mux))
	server := httptest.NewServer(handler)
	defer server.Close()

	fake := &liveLogFixture{db: db, ready: make(chan string, 1), release: make(chan struct{})}
	worker := actions.NewJobWorker(db, actions.NewSecretService(actions.NewPostgresActionSecretStore(db), nil), fake)
	done := make(chan struct{})
	var workerErr error
	go func() {
		defer close(done)
		_, workerErr = worker.RunOne(ctx)
	}()
	defer func() {
		cancel()
		// Always let the worker release its database connections before the
		// schema cleanup, including after a failed HTTP assertion.
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}()
	var jobID string
	select {
	case jobID = <-fake.ready:
	case <-done:
		t.Fatalf("worker exited before the live step: %v", workerErr)
	case <-ctx.Done():
		t.Fatal("live step did not start")
	}
	repoPath := "/api/v1/repos/" + owner.Username + "/" + repo.Name
	jobPath := "/actions/jobs/" + jobID + "/logs"
	path := repoPath + jobPath

	newRequest := func(url string, authenticated bool) *http.Request {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if authenticated {
			request.AddCookie(&http.Cookie{Name: api.SessionCookie, Value: "log-session"})
		}
		return request
	}
	check := func(url string, auth bool) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, newRequest(url, auth))
		return response
	}
	hidden := check(repoPath, false)
	if hidden.Code != http.StatusNotFound {
		t.Fatalf("private repo status %d", hidden.Code)
	}
	for _, suffix := range []string{"", "/stream", "/search?q=live"} {
		denied := check(path+suffix, false)
		if denied.Code != hidden.Code || denied.Body.String() != hidden.Body.String() {
			t.Fatalf("unavailable log returned status %d, body %q", denied.Code, denied.Body.String())
		}
	}
	crossRepo := "/api/v1/repos/" + owner.Username + "/" + other.Name + jobPath
	if response := check(crossRepo, true); response.Code != http.StatusNotFound {
		t.Fatalf("cross-repo log status %d", response.Code)
	}
	if response := check(path, true); response.Code != http.StatusConflict {
		t.Fatalf("completed log route during execution returned %d", response.Code)
	}

	stream := func() *http.Response {
		t.Helper()
		response, err := server.Client().Do(newRequest(server.URL+path+"/stream", true))
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			t.Fatalf("live log status %d", response.StatusCode)
		}
		t.Cleanup(func() { _ = response.Body.Close() })
		return response
	}
	disconnected := stream()
	line, err := bufio.NewReader(disconnected.Body).ReadString('\n')
	if err != nil || line != "live first line\n" {
		t.Fatalf("live chunk before completion = %q, %v", line, err)
	}
	disconnected.Body.Close()
	slow := stream()
	close(fake.release)
	select {
	case <-done:
		if workerErr != nil {
			t.Fatal(workerErr)
		}
	case <-ctx.Done():
		t.Fatal("worker was blocked by an unread stream")
	}
	data, err := io.ReadAll(slow.Body)
	if err != nil || !strings.HasSuffix(string(data), actions.LogTruncationMarker) ||
		slow.Trailer.Get("X-GitNest-Log-Truncated") != "true" {
		t.Fatalf("live response body %q, trailer %v, err %v", data, slow.Trailer, err)
	}

	if response := check(path, true); response.Code != http.StatusOK || response.Body.String() != string(data) ||
		response.Header().Get("X-GitNest-Log-Truncated") != "true" {
		t.Fatalf("completed response %d, body %q, headers %v", response.Code, response.Body.String(), response.Header())
	}
	request := newRequest(path, true)
	request.Header.Set("Range", "bytes=0-3")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusPartialContent || response.Body.String() != "live" {
		t.Fatalf("range response %d, body %q", response.Code, response.Body.String())
	}
	response = check(path+"/search?q=line&step=0", true)
	var found actions.JobLogSearch
	decodeInto(t, response, &found)
	if response.Code != http.StatusOK || !found.Truncated || len(found.Steps) != 1 ||
		found.Steps[0].ID != "first" || found.Steps[0].End != int64(len(data)) {
		t.Fatalf("search response %d, match %+v", response.Code, found)
	}
}

type liveLogFixture struct {
	db      *sql.DB
	ready   chan string
	release chan struct{}
}

func (f *liveLogFixture) Run(ctx context.Context, job actions.JobAssignment, logs actions.StepLogSink) (actions.JobCompletion, error) {
	id := job.Job.ID
	if err := logs.BeginStep(ctx, id, 0, "first", "First step"); err != nil {
		return actions.JobCompletion{}, err
	}
	if err := logs.Write(ctx, id, 0, []byte("live first line\n")); err != nil {
		return actions.JobCompletion{}, err
	}
	f.ready <- id
	select {
	case <-ctx.Done():
		return actions.JobCompletion{}, ctx.Err()
	case <-f.release:
	}
	if err := logs.Write(ctx, id, 0, []byte(actions.LogTruncationMarker)); err != nil {
		return actions.JobCompletion{}, err
	}
	// The Actions storage tests exercise the cap. Mark this small fixture
	// as truncated so the HTTP test can check both header and trailer.
	if _, err := f.db.ExecContext(ctx, `UPDATE job_log_state SET truncated = true WHERE job_id = $1`, id); err != nil {
		return actions.JobCompletion{}, err
	}
	err := logs.EndStep(ctx, id, 0, actions.ConclusionSuccess)
	return actions.JobCompletion{Conclusion: actions.ConclusionSuccess}, err
}
