package pullrequest_test

import (
	"context"
	"testing"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/repository"
)

func TestPostgresStoreLifecycleAndSharedNumbering(t *testing.T) {
	schema := postgrestest.NewSchema(t)
	ctx := context.Background()
	accounts := identity.NewService(identity.NewPostgresStore(schema.Client.DB), identity.Argon2idHasher{})
	owner, err := accounts.CreateInitialAdmin(ctx, identity.CreateInitialAdminInput{
		Username: "owner", Email: "owner@example.com", Password: "correct horse battery staple",
	})
	if err != nil {
		t.Fatal(err)
	}
	repositories := repository.NewService(repository.NewPostgresStore(schema.Client.DB))
	repo, err := repositories.Create(ctx, repository.CreateInput{
		Actor: repository.User(owner.ID, false), OwnerID: owner.ID, Name: "pull-requests",
		Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}

	store := pullrequest.NewPostgresStore(schema.Client.DB)
	pr, err := store.Create(ctx, pullrequest.StoreCreate{
		ID: repo.ID, RepositoryID: repo.ID, AuthorID: owner.ID, Title: "first",
		Comparison: pullrequest.Comparison{
			BaseRepositoryID: repo.ID, HeadRepositoryID: repo.ID, BaseRef: "main", HeadRef: "feature",
			BaseOID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadOID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			MergeBaseOID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		},
		Draft: true,
		Event: audit.Event{
			Action: audit.ActionPullRequestOpened, ActorID: owner.ID, ActorKind: audit.ActorUser,
			ScopeType: audit.ScopePullRequest, ScopeID: repo.ID,
			SubjectType: audit.SubjectPullRequest, SubjectID: repo.ID,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if pr.Number != 1 || pr.State != pullrequest.StateOpen {
		t.Fatalf("created pull request = %+v", pr)
	}
	var next int64
	if err := schema.Client.DB.QueryRowContext(ctx, `SELECT next_issue_number FROM repositories WHERE id = $1`, repo.ID).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if next != 2 {
		t.Fatalf("shared issue counter = %d, want 2", next)
	}
	found, err := store.Get(ctx, repo.ID, pr.Number)
	if err != nil || found.ID != pr.ID {
		t.Fatalf("Get = %+v, %v", found, err)
	}
	ready, err := store.SetDraft(ctx, pullrequest.StoreSetDraft{
		RepositoryID: repo.ID, Number: pr.Number, Draft: false, Expect: false,
		Event: audit.Event{
			Action: audit.ActionPullRequestReadyForReview, ActorID: owner.ID, ActorKind: audit.ActorUser,
			ScopeType: audit.ScopePullRequest, ScopeID: repo.ID, SubjectType: audit.SubjectPullRequest, SubjectID: repo.ID,
		},
	})
	if err != nil || ready.Draft {
		t.Fatalf("ready = %+v, %v", ready, err)
	}
	closed, err := store.SetState(ctx, pullrequest.StoreSetState{
		RepositoryID: repo.ID, Number: pr.Number, State: pullrequest.StateClosed, Expect: pullrequest.StateOpen,
		ActorID: owner.ID,
		Event: audit.Event{
			Action: audit.ActionPullRequestClosed, ActorID: owner.ID, ActorKind: audit.ActorUser,
			ScopeType: audit.ScopePullRequest, ScopeID: repo.ID, SubjectType: audit.SubjectPullRequest, SubjectID: repo.ID,
		},
	})
	if err != nil || closed.State != pullrequest.StateClosed {
		t.Fatalf("closed = %+v, %v", closed, err)
	}
	page, err := store.List(ctx, pullrequest.StoreList{RepositoryID: repo.ID, State: pullrequest.StateClosed, AuthorID: owner.ID})
	if err != nil || len(page.PullRequests) != 1 {
		t.Fatalf("list = %+v, %v", page, err)
	}
	events, err := store.Timeline(ctx, pr.ID)
	if err != nil || len(events) != 3 {
		t.Fatalf("timeline = %+v, %v", events, err)
	}
}
