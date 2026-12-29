package pullrequest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/go-gitnest/GitNest/internal/repository"
)

const (
	linkedRepoID  = "repo"
	linkedOtherID = "other"
	linkedThirdID = "third"
)

type linkedStoreFake struct {
	*lifecycleStoreFake
	links []LinkedIssue
}

func (f *linkedStoreFake) ListLinkedIssues(_ context.Context, _ string) ([]LinkedIssue, error) {
	return slices.Clone(f.links), nil
}

func (f *linkedStoreFake) LinkIssue(_ context.Context, input StoreLinkIssue) (LinkedIssue, error) {
	for index, link := range f.links {
		if link.RepositoryID == input.IssueRepositoryID && link.Number == input.IssueNumber {
			f.links[index].Explicit = true
			return f.links[index], nil
		}
	}
	link := LinkedIssue{
		ID: "link", PullRequestID: input.PullRequestID, RepositoryID: input.IssueRepositoryID,
		Number: input.IssueNumber, State: "open", Explicit: true, CreatedBy: input.ActorID,
	}
	f.links = append(f.links, link)
	return link, nil
}

func (f *linkedStoreFake) UnlinkIssue(_ context.Context, input StoreLinkIssue) error {
	for index, link := range f.links {
		if link.RepositoryID == input.IssueRepositoryID && link.Number == input.IssueNumber && link.Explicit {
			f.links[index].Explicit = false
			if !f.links[index].ClosingKeyword && !f.links[index].Referenced {
				f.links = slices.Delete(f.links, index, index+1)
			}
			return nil
		}
	}
	return ErrNotFound
}

func newLinkedFixture(levels map[string]repository.Level) (*LifecycleService, *linkedStoreFake) {
	store := &linkedStoreFake{lifecycleStoreFake: newLifecycleStoreFake()}
	store.rows[7] = PullRequest{
		ID: "pr", RepositoryID: linkedRepoID, Number: 7, AuthorID: "author",
		BaseRef: "main", HeadRef: "feature", State: StateOpen, Version: 1,
	}
	access := &lifecycleAccessFake{levels: levels}
	return NewLifecycleService(access, store, nil), store
}

func linkInput() LinkIssueInput {
	return LinkIssueInput{
		Actor: repository.User(testUserID, false), RepositoryID: linkedRepoID, Number: 7,
		IssueRepositoryID: linkedOtherID, IssueNumber: 3,
	}
}

func TestLinkIssueAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		levels map[string]repository.Level
		mutate func(*LinkIssueInput)
		want   error
	}{
		{"writer links a readable issue", map[string]repository.Level{
			linkedRepoID: repository.LevelWrite, linkedOtherID: repository.LevelRead}, nil, nil},
		{"reader may not link", map[string]repository.Level{
			linkedRepoID: repository.LevelRead, linkedOtherID: repository.LevelRead}, nil, ErrForbidden},
		{"private pull-request repository is not found", map[string]repository.Level{
			linkedOtherID: repository.LevelRead}, nil, ErrNotFound},
		{"private issue repository is not found", map[string]repository.Level{
			linkedRepoID: repository.LevelWrite}, nil, ErrNotFound},
		{"anonymous may not link", map[string]repository.Level{
			linkedRepoID: repository.LevelWrite, linkedOtherID: repository.LevelRead},
			func(input *LinkIssueInput) { input.Actor = repository.Anonymous() }, ErrForbidden},
		{"self link is invalid", map[string]repository.Level{
			linkedRepoID: repository.LevelWrite},
			func(input *LinkIssueInput) { input.IssueRepositoryID, input.IssueNumber = linkedRepoID, 7 },
			ErrInvalidLinkedIssue},
		{"non-positive number is invalid", map[string]repository.Level{
			linkedRepoID: repository.LevelWrite, linkedOtherID: repository.LevelRead},
			func(input *LinkIssueInput) { input.IssueNumber = 0 }, ErrInvalidLinkedIssue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, store := newLinkedFixture(tc.levels)
			input := linkInput()
			if tc.mutate != nil {
				tc.mutate(&input)
			}
			link, err := service.LinkIssue(t.Context(), input)
			if !errors.Is(err, tc.want) {
				t.Fatalf("link = %+v, %v; want error %v", link, err, tc.want)
			}
			if tc.want == nil && (!link.Explicit || len(store.links) != 1) {
				t.Fatalf("stored links = %+v", store.links)
			}
			if tc.want != nil && len(store.links) != 0 {
				t.Fatalf("a refused link was stored: %+v", store.links)
			}
		})
	}
}

func TestLinkIssueMergedPullRequestRefused(t *testing.T) {
	service, store := newLinkedFixture(map[string]repository.Level{
		linkedRepoID: repository.LevelWrite, linkedOtherID: repository.LevelRead,
	})
	pr := store.rows[7]
	pr.State = StateMerged
	store.rows[7] = pr
	if _, err := service.LinkIssue(t.Context(), linkInput()); !errors.Is(err, ErrAlreadyMerged) {
		t.Fatalf("link on merged pull request = %v, want %v", err, ErrAlreadyMerged)
	}
	if err := service.UnlinkIssue(t.Context(), linkInput()); !errors.Is(err, ErrAlreadyMerged) {
		t.Fatalf("unlink on merged pull request = %v, want %v", err, ErrAlreadyMerged)
	}
}

func TestUnlinkIssueKeepsKeywordLink(t *testing.T) {
	service, store := newLinkedFixture(map[string]repository.Level{
		linkedRepoID: repository.LevelWrite, linkedOtherID: repository.LevelRead,
	})
	store.links = []LinkedIssue{{
		RepositoryID: linkedOtherID, Number: 3, Explicit: true, ClosingKeyword: true, Referenced: true,
	}}
	if err := service.UnlinkIssue(t.Context(), linkInput()); err != nil {
		t.Fatal(err)
	}
	if len(store.links) != 1 || store.links[0].Explicit || !store.links[0].ClosesOnMerge() {
		t.Fatalf("keyword link after unlink = %+v", store.links)
	}
	// A second unlink has no explicit mark left to withdraw.
	if err := service.UnlinkIssue(t.Context(), linkInput()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second unlink = %v, want %v", err, ErrNotFound)
	}
}

func TestListLinkedIssuesHidesPrivateTargets(t *testing.T) {
	service, store := newLinkedFixture(map[string]repository.Level{
		linkedRepoID: repository.LevelRead, linkedOtherID: repository.LevelRead,
	})
	store.links = []LinkedIssue{
		{RepositoryID: linkedRepoID, Number: 1, ClosingKeyword: true},
		{RepositoryID: linkedOtherID, Number: 2, Explicit: true},
		{RepositoryID: linkedThirdID, Number: 3, Explicit: true, Title: "private"},
		{RepositoryID: linkedRepoID, Number: 4, Referenced: true},
	}
	links, err := service.ListLinkedIssues(t.Context(), GetInput{
		Actor: repository.User(testUserID, false), RepositoryID: linkedRepoID, Number: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 2 || links[0].Number != 1 || links[1].Number != 2 {
		t.Fatalf("visible linked issues = %+v, want the same-repository and readable ones only", links)
	}
	// A reader who cannot see the pull request's repository gets the
	// same not-found as a missing pull request.
	service, _ = newLinkedFixture(map[string]repository.Level{})
	if _, err := service.ListLinkedIssues(t.Context(), GetInput{
		Actor: repository.Anonymous(), RepositoryID: linkedRepoID, Number: 7,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("private list = %v, want %v", err, ErrNotFound)
	}
}

// The keyword set is the documented one from internal/references, and
// the exemptions travel with it: code and quotes record at most a plain
// reference, never a closing intent.
func TestBodyTargetsClosingKeywords(t *testing.T) {
	service, _ := newLinkedFixture(map[string]repository.Level{linkedRepoID: repository.LevelWrite})
	actor := repository.User(testUserID, false)
	for _, word := range strings.Fields("close closes closed fix fixes fixed resolve resolves resolved") {
		targets, err := service.bodyTargets(t.Context(), actor, linkedRepoID,
			"See #1, "+strings.ToUpper(word)+": #2 and #3")
		if err != nil {
			t.Fatal(err)
		}
		want := []LinkedTarget{
			{RepositoryID: linkedRepoID, Number: 1},
			{RepositoryID: linkedRepoID, Number: 2, Closing: true},
			{RepositoryID: linkedRepoID, Number: 3},
		}
		if !slices.Equal(targets, want) {
			t.Errorf("%s yielded %+v, want %+v", word, targets, want)
		}
	}
	for _, body := range []string{
		"```\nfixes #1\n```",
		"~~~md\ncloses #1\n~~~",
		"    closes #1",
		"Here is `fixes #1` inline.",
		"> Fixes #1",
		"- > closes #1",
		"She wrote \"please fix #1\" and 'resolve #2'.",
		"[fixes #1](/other)",
		"prefixes #1 and discloses #2",
	} {
		targets, err := service.bodyTargets(t.Context(), actor, linkedRepoID, body)
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range targets {
			if target.Closing {
				t.Errorf("%q would close #%d", body, target.Number)
			}
		}
	}
	// A number named plainly and with a keyword is one closing target.
	targets, err := service.bodyTargets(t.Context(), actor, linkedRepoID, "See #5. Fixes #5.")
	if err != nil {
		t.Fatal(err)
	}
	if want := []LinkedTarget{{RepositoryID: linkedRepoID, Number: 5, Closing: true}}; !slices.Equal(targets, want) {
		t.Fatalf("repeated target = %+v, want %+v", targets, want)
	}
	// Without a references service a qualified reference stays
	// unresolved and unrecorded rather than guessed at.
	targets, err = service.bodyTargets(t.Context(), actor, linkedRepoID, "Fixes owner/other#9")
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 0 {
		t.Fatalf("unresolved qualified target recorded: %+v", targets)
	}
}
