package issues

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// The assignment service rules, against the fake store. Eligibility itself
// is a database predicate and is asserted against PostgreSQL in
// assignees_postgres_test.go; what is asserted here is who may assign, the
// cap, idempotence, and that a template's names reach the store de-duplicated.

func TestAssigningRequiresWrite(t *testing.T) {
	f := newFixture(t, repository.LevelWrite)
	issue := f.open(t, author(aliceID), "assign me")

	// A reader may not assign, and neither may the issue's author on the
	// strength of authorship alone: assignment is metadata, like a label.
	f.access.level = repository.LevelRead
	if _, _, err := f.service.Assign(context.Background(), AssignInput{
		Actor: author(aliceID), RepositoryID: repoID, Number: issue.Number, UserID: bobID,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("assign as a reader/author = %v, want ErrForbidden", err)
	}
	if _, err := f.service.Unassign(context.Background(), UnassignInput{
		Actor: author(aliceID), RepositoryID: repoID, Number: issue.Number, UserID: bobID,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unassign as a reader/author = %v, want ErrForbidden", err)
	}

	// A caller with no access at all gets not-found, so a private
	// repository's issue numbers cannot be probed through assignment.
	f.access.level = repository.LevelNone
	if _, _, err := f.service.Assign(context.Background(), AssignInput{
		Actor: author(carolID), RepositoryID: repoID, Number: issue.Number, UserID: bobID,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("assign with no access = %v, want ErrNotFound", err)
	}
}

func TestAssignUnassignAndList(t *testing.T) {
	f := newFixture(t, repository.LevelWrite)
	issue := f.open(t, author(aliceID), "assign me")

	assignees, inserted, err := f.service.Assign(context.Background(), AssignInput{
		Actor: author(aliceID), RepositoryID: repoID, Number: issue.Number, UserID: bobID,
	})
	if err != nil || !inserted || len(assignees) != 1 || assignees[0].UserID != bobID {
		t.Fatalf("Assign = %v, %v, %v", assignees, inserted, err)
	}

	// Assigning again is idempotent and writes no second record.
	events := len(f.store.events)
	assignees, inserted, err = f.service.Assign(context.Background(), AssignInput{
		Actor: author(aliceID), RepositoryID: repoID, Number: issue.Number, UserID: bobID,
	})
	if err != nil || inserted || len(assignees) != 1 {
		t.Fatalf("second Assign = %v, %v, %v", assignees, inserted, err)
	}
	if len(f.store.events) != events {
		t.Error("an idempotent assign wrote a record")
	}

	// The record names the assignment action.
	if got := f.store.events[events-1].Action; got != audit.ActionIssueAssigned {
		t.Errorf("the assignment record action = %q, want %q", got, audit.ActionIssueAssigned)
	}

	// Reading the list needs only read.
	f.access.level = repository.LevelRead
	assignees, err = f.service.Assignees(context.Background(), AssigneesInput{
		Actor: author(carolID), RepositoryID: repoID, Number: issue.Number,
	})
	if err != nil || len(assignees) != 1 {
		t.Fatalf("Assignees as a reader = %v, %v", assignees, err)
	}

	f.access.level = repository.LevelWrite
	assignees, err = f.service.Unassign(context.Background(), UnassignInput{
		Actor: author(aliceID), RepositoryID: repoID, Number: issue.Number, UserID: bobID,
	})
	if err != nil || len(assignees) != 0 {
		t.Fatalf("Unassign = %v, %v", assignees, err)
	}
	if _, err := f.service.Unassign(context.Background(), UnassignInput{
		Actor: author(aliceID), RepositoryID: repoID, Number: issue.Number, UserID: bobID,
	}); !errors.Is(err, ErrNotAssigned) {
		t.Fatalf("unassigning an unassigned account = %v, want ErrNotAssigned", err)
	}
}

func TestAssigningAnIneligibleAccountIsRefused(t *testing.T) {
	f := newFixture(t, repository.LevelWrite)
	issue := f.open(t, author(aliceID), "assign me")
	f.store.ineligible[carolID] = true

	if _, _, err := f.service.Assign(context.Background(), AssignInput{
		Actor: author(aliceID), RepositoryID: repoID, Number: issue.Number, UserID: carolID,
	}); !errors.Is(err, ErrAssigneeIneligible) {
		t.Fatalf("assigning an ineligible account = %v, want ErrAssigneeIneligible", err)
	}
	if _, _, err := f.service.Assign(context.Background(), AssignInput{
		Actor: author(aliceID), RepositoryID: repoID, Number: issue.Number, UserID: "",
	}); !errors.Is(err, ErrAssigneeIneligible) {
		t.Fatalf("assigning nobody = %v, want ErrAssigneeIneligible", err)
	}
}

func TestTheAssigneeCap(t *testing.T) {
	f := newFixture(t, repository.LevelWrite)
	issue := f.open(t, author(aliceID), "assign everybody")
	for index := 0; index < MaxAssignees; index++ {
		userID := fmt.Sprintf("01920000-0000-7000-8000-%012d", index)
		if _, _, err := f.service.Assign(context.Background(), AssignInput{
			Actor: author(aliceID), RepositoryID: repoID, Number: issue.Number, UserID: userID,
		}); err != nil {
			t.Fatalf("assign %d: %v", index, err)
		}
	}
	if _, _, err := f.service.Assign(context.Background(), AssignInput{
		Actor: author(aliceID), RepositoryID: repoID, Number: issue.Number, UserID: bobID,
	}); !errors.Is(err, ErrTooManyAssignees) {
		t.Fatalf("assigning past the cap = %v, want ErrTooManyAssignees", err)
	}
}

func TestTemplateAssigneesReachTheStoreDeduped(t *testing.T) {
	f := newFixture(t, repository.LevelRead)
	if _, err := f.service.Create(context.Background(), CreateInput{
		Actor: author(aliceID), RepositoryID: repoID, Title: "from a template",
		TemplateAssignees: []string{"Bob", "bob", " carol ", "", "CAROL"},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	want := []string{"Bob", "carol"}
	if len(f.store.templateAssignees) != len(want) {
		t.Fatalf("template assignees = %v, want %v", f.store.templateAssignees, want)
	}
	for index := range want {
		if f.store.templateAssignees[index] != want[index] {
			t.Fatalf("template assignees = %v, want %v", f.store.templateAssignees, want)
		}
	}
}

func TestListingByAssignee(t *testing.T) {
	f := newFixture(t, repository.LevelWrite)
	assigned := f.open(t, author(aliceID), "assigned")
	f.open(t, author(aliceID), "unassigned")
	if _, _, err := f.service.Assign(context.Background(), AssignInput{
		Actor: author(aliceID), RepositoryID: repoID, Number: assigned.Number, UserID: bobID,
	}); err != nil {
		t.Fatalf("Assign: %v", err)
	}

	page, err := f.service.List(context.Background(), ListInput{
		Actor: author(aliceID), RepositoryID: repoID, AssigneeID: bobID,
	})
	if err != nil || len(page.Issues) != 1 || page.Issues[0].Number != assigned.Number {
		t.Fatalf("List by assignee = %v, %v", page.Issues, err)
	}
	page, err = f.service.List(context.Background(), ListInput{
		Actor: author(aliceID), RepositoryID: repoID, NoAssignee: true,
	})
	if err != nil || len(page.Issues) != 1 || page.Issues[0].Number == assigned.Number {
		t.Fatalf("List with no assignee = %v, %v", page.Issues, err)
	}
}
