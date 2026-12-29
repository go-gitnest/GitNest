package pullrequest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

type reviewThreadStoreFake struct {
	*lifecycleStoreFake
	ReviewThreadStore
	participant bool
	created     *StoreCreateReviewThread
	resolution  *StoreSetReviewThreadResolution
}

func (f *reviewThreadStoreFake) CreateReviewThread(_ context.Context, input StoreCreateReviewThread) (ReviewThread, error) {
	f.created = &input
	return ReviewThread{}, nil
}

func (f *reviewThreadStoreFake) HasReviewThreadParticipant(context.Context, string, string, string) (bool, error) {
	return f.participant, nil
}

func (f *reviewThreadStoreFake) SetReviewThreadResolution(_ context.Context, input StoreSetReviewThreadResolution) error {
	f.resolution = &input
	return nil
}

func TestReviewThreadResolutionRequiresReadAndWriteOrParticipation(t *testing.T) {
	for _, test := range []struct {
		name        string
		level       repository.Level
		actor       repository.Principal
		participant bool
		wantErr     error
	}{
		{"participant without read", repository.LevelNone, repository.User(testUserID, false), true, ErrNotFound},
		{"anonymous reader", repository.LevelRead, repository.Anonymous(), false, ErrAnonymousReviewComment},
		{"nonparticipant reader", repository.LevelRead, repository.User(testUserID, false), false, ErrForbidden},
		{"participant reader", repository.LevelRead, repository.User(testUserID, false), true, nil},
		{"nonparticipant writer", repository.LevelWrite, repository.User(testUserID, false), false, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &reviewThreadStoreFake{lifecycleStoreFake: newLifecycleStoreFake(), participant: test.participant}
			store.rows[7] = PullRequest{ID: "pr-id", RepositoryID: testRepoID, Number: 7, AuthorID: testUserID}
			access := &lifecycleAccessFake{levels: map[string]repository.Level{testRepoID: test.level}}
			service := NewLifecycleService(access, store, nil)
			input := SetReviewThreadResolutionInput{Actor: test.actor, RepositoryID: testRepoID, Number: 7, ThreadID: uuid.NewString()}
			if err := service.ResolveReviewThread(context.Background(), input); !errors.Is(err, test.wantErr) {
				t.Fatalf("resolve = %v, want %v", err, test.wantErr)
			}
			if test.wantErr != nil {
				if store.resolution != nil {
					t.Fatal("denied resolution reached storage")
				}
				return
			}
			if store.resolution == nil || !store.resolution.Resolved || store.resolution.ThreadID != input.ThreadID || store.resolution.PullRequestID != "pr-id" {
				t.Fatalf("stored resolution = %+v", store.resolution)
			}
		})
	}
}

func TestCreateReviewThreadValidatesAnchorAndBody(t *testing.T) {
	ctx := context.Background()
	store := &reviewThreadStoreFake{lifecycleStoreFake: newLifecycleStoreFake()}
	store.rows[7] = PullRequest{ID: "pr-id", RepositoryID: testRepoID, Number: 7, ResolvedHeadOID: "current-head", Version: 3}
	service := NewLifecycleService(&lifecycleAccessFake{levels: map[string]repository.Level{testRepoID: repository.LevelRead}}, store, nil)
	input := CreateReviewThreadInput{
		Actor: repository.User(testUserID, false), RepositoryID: testRepoID, Number: 7, Body: "  comment\n",
		Anchor: ReviewAnchor{FilePath: "src/file.go", Side: DiffSideLeft, Line: 9, HeadOID: "current-head"},
	}
	for _, anchor := range []ReviewAnchor{
		{Side: DiffSideLeft, Line: 9, HeadOID: "current-head"},
		{FilePath: "../file.go", Side: DiffSideLeft, Line: 9, HeadOID: "current-head"},
		{FilePath: "/src/file.go", Side: DiffSideLeft, Line: 9, HeadOID: "current-head"},
		{FilePath: "src/file.go", Side: "both", Line: 9, HeadOID: "current-head"},
		{FilePath: "src/file.go", Side: DiffSideLeft, HeadOID: "current-head"},
		{FilePath: "src/file.go", Side: DiffSideLeft, StartLine: -1, Line: 9, HeadOID: "current-head"},
		{FilePath: "src/file.go", Side: DiffSideLeft, StartLine: 10, Line: 9, HeadOID: "current-head"},
		{FilePath: "src/file.go", Side: DiffSideLeft, Line: 9},
	} {
		invalid := input
		invalid.Anchor = anchor
		if _, err := service.CreateReviewThread(ctx, invalid); !errors.Is(err, ErrInvalidReviewAnchor) {
			t.Errorf("create thread with anchor %+v = %v, want invalid anchor", anchor, err)
		}
	}
	for _, body := range []string{"  \n", "\xff", "\x00", strings.Repeat("字", MaxBodyLength+1)} {
		invalid := input
		invalid.Body = body
		if _, err := service.CreateReviewThread(ctx, invalid); !errors.Is(err, ErrInvalidReviewComment) {
			t.Errorf("create thread with malformed body = %v, want invalid comment", err)
		}
	}
	stale := input
	stale.Anchor.HeadOID = "previous-head"
	if _, err := service.CreateReviewThread(ctx, stale); !errors.Is(err, ErrConflict) {
		t.Fatalf("create thread on stale head = %v, want conflict", err)
	}
	if store.created != nil {
		t.Fatalf("invalid thread reached storage: %+v", store.created)
	}
	if _, err := service.CreateReviewThread(ctx, input); err != nil {
		t.Fatal(err)
	}
	if created := store.created; created == nil || created.Anchor != input.Anchor || created.ExpectedVersion != 3 || created.Comment.Body != input.Body {
		t.Fatalf("stored thread = %+v", created)
	}
}
