package pullrequest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-gitnest/GitNest/internal/repository"
)

const checkTestHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func TestSubmitCheckRunAuthorization(t *testing.T) {
	actor := repository.User(testUserID, false)
	for _, tc := range []struct {
		name     string
		actor    repository.Principal
		level    repository.Level
		required bool
		want     error
	}{
		{name: "anonymous", actor: repository.Anonymous(), level: repository.LevelWrite, want: ErrAnonymousCheckSubmitter},
		{name: "hidden repository", actor: actor, level: repository.LevelNone, want: ErrNotFound},
		{name: "reader", actor: actor, level: repository.LevelRead, want: ErrForbidden},
		{name: "writer", actor: actor, level: repository.LevelWrite, want: ErrForbidden},
		{name: "admin reporting", actor: actor, level: repository.LevelAdmin},
		{name: "admin declaring required", actor: actor, level: repository.LevelAdmin, required: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			service, store := newCheckRunFixture(tc.level)
			run, err := service.SubmitCheckRun(ctx, SubmitCheckRunInput{
				Actor: tc.actor, RepositoryID: testRepoID, Number: 1, Name: "build",
				HeadOID: checkTestHead, Status: CheckStatusQueued, Required: tc.required,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("submission = %v, want %v", err, tc.want)
			}
			if tc.want != nil {
				if store.report != nil {
					t.Fatalf("denied submission reached the store: %+v", store.report)
				}
				return
			}
			if store.report == nil || run.PullRequestID != "pr" || run.HeadOID != checkTestHead ||
				run.Required != tc.required || store.report.Event.ActorID != tc.actor.UserID {
				t.Fatalf("report = %+v, run = %+v", store.report, run)
			}
		})
	}
}

func TestSubmitCheckRunRejectsInvalidAndStaleReports(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*SubmitCheckRunInput)
		want   error
	}{
		{"empty name", func(in *SubmitCheckRunInput) { in.Name = " " }, ErrInvalidCheckName},
		{"abbreviated OID", func(in *SubmitCheckRunInput) { in.HeadOID = checkTestHead[:12] }, ErrInvalidCheckHead},
		{"invalid status", func(in *SubmitCheckRunInput) { in.Status = "success" }, ErrInvalidCheckStatus},
		{"pending with conclusion", func(in *SubmitCheckRunInput) { in.Status = CheckStatusInProgress }, ErrInvalidCheckConclusion},
		{"completed without conclusion", func(in *SubmitCheckRunInput) { in.Conclusion = "" }, ErrInvalidCheckConclusion},
		{"unsafe details URL", func(in *SubmitCheckRunInput) { in.DetailsURL = "javascript:alert(1)" }, ErrInvalidCheckDetailsURL},
		{"stale head", func(in *SubmitCheckRunInput) { in.HeadOID = strings.Repeat("a", 40) }, ErrHeadRefMoved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, store := newCheckRunFixture(repository.LevelAdmin)
			input := SubmitCheckRunInput{
				Actor: repository.User(testUserID, false), RepositoryID: testRepoID, Number: 1,
				Name: "build", HeadOID: checkTestHead, Status: CheckStatusCompleted, Conclusion: CheckConclusionSuccess,
			}
			tc.change(&input)
			if _, err := service.SubmitCheckRun(context.Background(), input); !errors.Is(err, tc.want) || store.report != nil {
				t.Fatalf("submission = %v, want %v with no write, got %+v", err, tc.want, store.report)
			}
		})
	}
}

func TestListCheckRunsUsesReadablePRHead(t *testing.T) {
	input := GetInput{Actor: repository.User(testUserID, false), RepositoryID: testRepoID, Number: 1}
	service, store := newCheckRunFixture(repository.LevelRead)
	if _, err := service.ListCheckRuns(context.Background(), input); err != nil || store.listHead != checkTestHead || store.listPR != "pr" {
		t.Fatalf("list = %v, scoped to %q at %q", err, store.listPR, store.listHead)
	}
	service, store = newCheckRunFixture(repository.LevelNone)
	if _, err := service.ListCheckRuns(context.Background(), input); !errors.Is(err, ErrNotFound) || store.listPR != "" {
		t.Fatalf("hidden list = %v, scoped to %q", err, store.listPR)
	}
}

type checkRunStoreFake struct {
	*lifecycleStoreFake
	report   *StoreCheckRun
	listPR   string
	listHead string
}

func newCheckRunFixture(level repository.Level) (*LifecycleService, *checkRunStoreFake) {
	store := &checkRunStoreFake{lifecycleStoreFake: newLifecycleStoreFake()}
	store.rows[1] = PullRequest{
		ID: "pr", Number: 1, RepositoryID: testRepoID, HeadRepositoryID: testRepoID, ResolvedHeadOID: checkTestHead,
	}
	access := &lifecycleAccessFake{levels: map[string]repository.Level{testRepoID: level}}
	return NewLifecycleService(access, store, nil), store
}

func (s *checkRunStoreFake) UpsertCheckRun(_ context.Context, input StoreCheckRun) (CheckRun, error) {
	s.report = &input
	return input.Run, nil
}

func (s *checkRunStoreFake) ListCheckRuns(_ context.Context, id, headOID string) ([]CheckRun, error) {
	s.listPR, s.listHead = id, headOID
	return nil, nil
}
