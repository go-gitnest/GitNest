package issues

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/references"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type timelineAccess map[string]repository.Level

func (levels timelineAccess) Require(ctx context.Context, actor repository.Principal, id string, required repository.Level) (repository.Repository, repository.Level, error) {
	return (&fakeAccess{level: levels[id]}).Require(ctx, actor, id, required)
}

func TestTimelineChecksBothEndsBeforePagination(t *testing.T) {
	f := newFixture(t, repository.LevelWrite)
	issue := f.open(t, author(aliceID), "source")
	levels := timelineAccess{repoID: repository.LevelRead}
	f.service.access = levels
	for i := range MaxPageSize {
		f.store.timeline = append(f.store.timeline, TimelineRow{ID: fmt.Sprintf("%03d", i),
			LinkedRepositoryID: "private", TimelineEvent: TimelineEvent{Action: CrossReferenced}})
	}
	f.store.timeline = append(f.store.timeline,
		TimelineRow{ID: "101", TimelineEvent: TimelineEvent{Action: Commented}},
		TimelineRow{ID: "102", LinkedRepositoryID: "private", TimelineEvent: TimelineEvent{Action: Referenced}})
	input := TimelineInput{GetInput: GetInput{Actor: author(bobID), RepositoryID: repoID, Number: issue.Number}, PerPage: 1}
	page, err := f.service.Timeline(t.Context(), input)
	if err != nil || len(page.Events) != 1 || page.Events[0].Action != Commented || page.HasMore {
		t.Fatalf("hidden references shifted the page: %+v, %v", page, err)
	}
	levels["private"] = repository.LevelRead
	page, err = f.service.Timeline(t.Context(), input)
	if err != nil || len(page.Events) != 1 || page.Events[0].Action != CrossReferenced || !page.HasMore {
		t.Fatalf("visible references: %+v, %v", page, err)
	}
	delete(levels, repoID)
	if _, err := f.service.Timeline(t.Context(), input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unreadable source: %v", err)
	}
}

func TestClosingReferencesRequireTargetWriteEvenForAuthor(t *testing.T) {
	f := newFixture(t, repository.LevelWrite)
	source := f.open(t, author(aliceID), "source")
	target := f.open(t, author(aliceID), "target")
	levels := timelineAccess{repoID: repository.LevelWrite, "other": repository.LevelRead}
	f.service.access = levels
	f.store.outgoing = []references.Outgoing{{TargetRepositoryID: "other", TargetNumber: target.Number, Closing: true}}
	input := GetInput{Actor: author(aliceID), RepositoryID: repoID, Number: source.Number}
	apply := func() {
		t.Helper()
		if err := f.service.ApplyClosingReferences(t.Context(), input, audit.RequestContext{}); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	if f.store.issues[target.Number].State != StateOpen {
		t.Fatal("the author allowance bypassed write permission")
	}
	levels["other"] = repository.LevelWrite
	apply()
	apply()
	if f.store.issues[target.Number].State != StateClosed || len(f.store.events) != 3 {
		t.Fatal("expected one audited close across two attempts")
	}
}

func TestTimelineClosedByPullRequestAttributionVisibility(t *testing.T) {
	f := newFixture(t, repository.LevelWrite)
	issue := f.open(t, author(aliceID), "closed by a merge")
	levels := timelineAccess{repoID: repository.LevelRead}
	f.service.access = levels
	f.store.timeline = []TimelineRow{{
		ID: "001", ClosedByPullRequestRepositoryID: "private",
		TimelineEvent: TimelineEvent{
			Action: "issue.closed", From: "open", To: "closed",
			ClosedByPullRequestOwner: "owner", ClosedByPullRequestRepository: "secret",
			ClosedByPullRequestNumber: 9,
		},
	}}
	input := TimelineInput{GetInput: GetInput{Actor: author(bobID), RepositoryID: repoID, Number: issue.Number}}
	page, err := f.service.Timeline(t.Context(), input)
	if err != nil || len(page.Events) != 1 {
		t.Fatalf("timeline = %+v, %v", page, err)
	}
	// The closure is the issue's own history and stays; the private
	// pull request's identity does not.
	event := page.Events[0]
	if event.Action != "issue.closed" || event.ClosedByPullRequestNumber != 0 ||
		event.ClosedByPullRequestOwner != "" || event.ClosedByPullRequestRepository != "" {
		t.Fatalf("private attribution leaked: %+v", event)
	}
	levels["private"] = repository.LevelRead
	page, err = f.service.Timeline(t.Context(), input)
	if err != nil || len(page.Events) != 1 || page.Events[0].ClosedByPullRequestNumber != 9 ||
		page.Events[0].ClosedByPullRequestRepository != "secret" {
		t.Fatalf("visible attribution = %+v, %v", page, err)
	}
}
