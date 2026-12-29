package pullrequest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/repository"
)

const suggestionPath = "notes.txt"
const suggestionPatch = "@@ -1,6 +1,6 @@\n header\n-original spelling\n+reviewed spelling\n unchanged\n remove this\n and this\n footer\n"

type suggestionStoreFake struct {
	*lifecycleStoreFake
	ReviewThreadStore
	threads []ReviewThread
	reads   int
}

func (s *suggestionStoreFake) ListReviewThreads(_ context.Context, id string, _ bool) ([]ReviewThread, error) {
	s.reads++
	if id != s.rows[1].ID {
		return nil, ErrNotFound
	}
	return s.threads, nil
}

type suggestionFixture struct {
	service    *LifecycleService
	store      *suggestionStoreFake
	comparison *lifecycleComparisonFake
	access     *lifecycleAccessFake
	input      GetInput
}

func newSuggestionFixture() suggestionFixture {
	store := &suggestionStoreFake{lifecycleStoreFake: newLifecycleStoreFake()}
	comparison := &lifecycleComparisonFake{comparison: Comparison{
		BaseOID: "base-1", HeadOID: "head-1", Files: []platformgit.DiffFile{{Path: suggestionPath, OldPath: suggestionPath, Patch: suggestionPatch}},
	}}
	store.rows[1] = PullRequest{
		ID: "pr", Number: 1, RepositoryID: testRepoID, HeadRepositoryID: testForkID,
		BaseRef: "main", HeadRef: "feature", ResolvedBaseOID: "base-1", ResolvedHeadOID: "head-1", DiffVersionID: "version-1",
	}
	access := &lifecycleAccessFake{levels: map[string]repository.Level{testRepoID: repository.LevelRead, testForkID: repository.LevelRead}}
	return suggestionFixture{
		service: NewLifecycleService(access, store, comparison), store: store, comparison: comparison, access: access,
		input: GetInput{Actor: repository.User(testUserID, false), RepositoryID: testRepoID, Number: 1},
	}
}

func (f suggestionFixture) addSuggestion(t *testing.T, id string, anchor ReviewAnchor, body string) SuggestionSelection {
	t.Helper()
	pr := f.store.rows[1]
	anchor.HeadOID = pr.ResolvedHeadOID
	thread := ReviewThread{
		ID: "thread-" + id, PullRequestID: pr.ID, DiffVersionID: pr.DiffVersionID, Anchor: anchor,
		AnchorFingerprint: comparisonAnchorFingerprint(f.comparison.comparison, anchor),
		Comments:          []ReviewComment{{ID: id, ThreadID: "thread-" + id, Body: body, Version: 1}},
	}
	if thread.AnchorFingerprint == "" {
		t.Fatal("missing anchor fingerprint for fixture")
	}
	f.store.threads = append(f.store.threads, thread)
	return SuggestionSelection{CommentID: id, CommentVersion: 1, StartOffset: strings.Index(body, "```suggestion")}
}

func TestApplyReviewSuggestionsProducesReplacementPlan(t *testing.T) {
	f := newSuggestionFixture()
	first := f.addSuggestion(t, "first", ReviewAnchor{FilePath: suggestionPath, Side: DiffSideRight, Line: 2},
		"Fix the spelling:\n\n```suggestion\ncorrected spelling\na second line\n```")
	second := f.addSuggestion(t, "second", ReviewAnchor{FilePath: suggestionPath, Side: DiffSideRight, StartLine: 4, Line: 5},
		"```suggestion\n```")
	listed, err := f.service.ListReviewSuggestions(t.Context(), f.input)
	if err != nil || len(listed) != 2 || listed[0].Selection != first || listed[1].Selection != second || listed[0].Stale || listed[1].Stale {
		t.Fatalf("list = %+v, %v", listed, err)
	}
	plan, err := f.service.ApplyReviewSuggestions(t.Context(), ApplyReviewSuggestionsInput{GetInput: f.input, Selections: []SuggestionSelection{first, second}})
	want := []SuggestionReplacement{
		{Path: suggestionPath, StartLine: 4, EndLine: 5, Replacement: ""},
		{Path: suggestionPath, StartLine: 2, EndLine: 2, Replacement: "corrected spelling\na second line\n"},
	}
	if err != nil || !slices.Equal(plan.Replacements, want) || plan.Revision != currentDiffRevision(f.store.rows[1]) {
		t.Fatalf("plan = %+v, %v, want replacements %+v", plan, err, want)
	}
	result := "header\nreviewed spelling\nunchanged\nremove this\nand this\nfooter\n"
	for _, replacement := range plan.Replacements {
		lines := strings.SplitAfter(result, "\n")
		result = strings.Join(lines[:replacement.StartLine-1], "") + replacement.Replacement + strings.Join(lines[replacement.EndLine:], "")
	}
	if want := "header\ncorrected spelling\na second line\nunchanged\nfooter\n"; result != want {
		t.Fatalf("result = %q, want %q", result, want)
	}
	if len(f.comparison.calls) != 2 || !f.comparison.calls[0].ReadOnly || !f.comparison.calls[1].ReadOnly {
		t.Fatalf("comparison calls = %+v, want one read-only comparison per request", f.comparison.calls)
	}
}

func TestApplyReviewSuggestionsRejectsOverlappingRanges(t *testing.T) {
	for _, test := range []struct {
		name       string
		start, end int
	}{
		{"same range", 2, 3},
		{"shared endpoint", 3, 4},
		{"contained line", 0, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSuggestionFixture()
			first := f.addSuggestion(t, "first", ReviewAnchor{FilePath: suggestionPath, Side: DiffSideRight, StartLine: 2, Line: 3}, "```suggestion\none\n```")
			second := f.addSuggestion(t, "second", ReviewAnchor{FilePath: suggestionPath, Side: DiffSideRight, StartLine: test.start, Line: test.end}, "```suggestion\ntwo\n```")
			plan, err := f.service.ApplyReviewSuggestions(t.Context(), ApplyReviewSuggestionsInput{GetInput: f.input, Selections: []SuggestionSelection{first, second}})
			if !errors.Is(err, ErrOverlappingSuggestions) || len(plan.Replacements) != 0 {
				t.Fatalf("overlapping plan = %+v, %v", plan, err)
			}
		})
	}
}

func TestReviewSuggestionFreshness(t *testing.T) {
	for _, test := range []struct {
		name       string
		patch      string
		outdated   bool
		unrecorded bool
		stale      bool
	}{
		{name: "unchanged range on a newer diff", patch: strings.Replace(suggestionPatch, " footer\n", "-footer\n+new footer\n", 1)},
		{name: "changed inside range", patch: strings.Replace(suggestionPatch, " unchanged\n", "-unchanged\n+edited\n", 1), stale: true},
		{name: "outdated thread with matching text", patch: suggestionPatch, outdated: true, stale: true},
		{name: "range unavailable in current patch", stale: true},
		{name: "live head advanced before refresh", patch: suggestionPatch, unrecorded: true, stale: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSuggestionFixture()
			selection := f.addSuggestion(t, "range", ReviewAnchor{FilePath: suggestionPath, Side: DiffSideRight, StartLine: 2, Line: 4}, "```suggestion\nreplacement\n```")
			f.store.threads[0].Outdated = test.outdated
			f.comparison.comparison.HeadOID = "head-2"
			f.comparison.comparison.Files[0].Patch = test.patch
			if !test.unrecorded {
				pr := f.store.rows[1]
				pr.DiffVersionID, pr.ResolvedHeadOID = "version-2", "head-2"
				f.store.rows[1] = pr
			}
			list, err := f.service.ListReviewSuggestions(t.Context(), f.input)
			if err != nil || len(list) != 1 || list[0].Stale != test.stale || list[0].DiffVersionID != "version-1" {
				t.Fatalf("list = %+v, %v, want stale = %v for original version", list, err, test.stale)
			}
			plan, err := f.service.ApplyReviewSuggestions(t.Context(), ApplyReviewSuggestionsInput{GetInput: f.input, Selections: []SuggestionSelection{selection}})
			if test.stale {
				if !errors.Is(err, ErrStaleSuggestion) || len(plan.Replacements) != 0 {
					t.Fatalf("stale plan = %+v, %v", plan, err)
				}
			} else if err != nil || len(plan.Replacements) != 1 || plan.Revision.ID != "version-2" || plan.Revision.HeadOID != "head-2" {
				t.Fatalf("current plan = %+v, %v", plan, err)
			}
		})
	}
}

func TestReviewSuggestionPlansUseHeadCoordinates(t *testing.T) {
	f := newSuggestionFixture()
	f.comparison.comparison.Files[0] = platformgit.DiffFile{
		Path: "renamed.txt", OldPath: suggestionPath,
		Patch: "@@ -1,4 +1,5 @@\n header\n+inserted\n context\n-deleted\n+new line\n footer\n",
	}
	left := f.addSuggestion(t, "left", ReviewAnchor{FilePath: suggestionPath, Side: DiffSideLeft, Line: 2}, "```suggestion\nreplacement\n```")
	right := f.addSuggestion(t, "right", ReviewAnchor{FilePath: "renamed.txt", Side: DiffSideRight, Line: 3}, "```suggestion\nanother replacement\n```")
	f.addSuggestion(t, "left missing", ReviewAnchor{FilePath: suggestionPath, Side: DiffSideLeft, Line: 3}, "```suggestion\ntext\n```")
	f.addSuggestion(t, "left split", ReviewAnchor{FilePath: suggestionPath, Side: DiffSideLeft, StartLine: 1, Line: 2}, "```suggestion\ntext\n```")
	list, err := f.service.ListReviewSuggestions(t.Context(), f.input)
	if err != nil || len(list) != 4 || list[0].Stale || list[1].Stale || !list[2].Stale || !list[3].Stale {
		t.Fatalf("suggestions on both sides = %+v, %v", list, err)
	}
	input := ApplyReviewSuggestionsInput{GetInput: f.input, Selections: []SuggestionSelection{left}}
	plan, err := f.service.ApplyReviewSuggestions(t.Context(), input)
	want := SuggestionReplacement{Path: "renamed.txt", StartLine: 3, EndLine: 3, Replacement: "replacement\n"}
	if err != nil || len(plan.Replacements) != 1 || plan.Replacements[0] != want {
		t.Fatalf("left-side plan = %+v, %v, want %+v", plan, err, want)
	}
	input.Selections = append(input.Selections, right)
	if _, err := f.service.ApplyReviewSuggestions(t.Context(), input); !errors.Is(err, ErrOverlappingSuggestions) {
		t.Fatalf("same target on both sides = %v, want overlap", err)
	}
}

func TestApplyReviewSuggestionsRechecksStoredComment(t *testing.T) {
	f := newSuggestionFixture()
	selection := f.addSuggestion(t, "comment", ReviewAnchor{FilePath: suggestionPath, Side: DiffSideRight, Line: 2}, "```suggestion\nfirst text\n```")
	comment := &f.store.threads[0].Comments[0]
	comment.Body = "```suggestion\nedited text\n```"
	comment.Version++
	input := ApplyReviewSuggestionsInput{GetInput: f.input, Selections: []SuggestionSelection{selection}}
	if _, err := f.service.ApplyReviewSuggestions(t.Context(), input); !errors.Is(err, ErrStaleSuggestion) {
		t.Fatalf("old selection after edit = %v, want stale", err)
	}
	deletedAt := time.Now()
	comment.DeletedAt = &deletedAt
	if list, err := f.service.ListReviewSuggestions(t.Context(), f.input); err != nil || len(list) != 0 {
		t.Fatalf("list after deletion = %+v, %v", list, err)
	}
}

func TestReviewSuggestionsRequireReadAccess(t *testing.T) {
	for _, deniedRepo := range []string{testRepoID, testForkID} {
		t.Run(deniedRepo, func(t *testing.T) {
			f := newSuggestionFixture()
			selection := f.addSuggestion(t, "private", ReviewAnchor{FilePath: suggestionPath, Side: DiffSideRight, Line: 2}, "```suggestion\nprivate replacement\n```")
			delete(f.access.levels, deniedRepo)
			if list, err := f.service.ListReviewSuggestions(t.Context(), f.input); !errors.Is(err, ErrNotFound) || len(list) != 0 {
				t.Fatalf("denied list = %+v, %v", list, err)
			}
			plan, err := f.service.ApplyReviewSuggestions(t.Context(), ApplyReviewSuggestionsInput{GetInput: f.input, Selections: []SuggestionSelection{selection}})
			if !errors.Is(err, ErrNotFound) || len(plan.Replacements) != 0 || plan.Revision != (DiffRevision{}) {
				t.Fatalf("denied plan = %+v, %v", plan, err)
			}
			if f.store.reads != 0 || len(f.comparison.calls) != 0 {
				t.Fatal("denied request reached review comments or the diff")
			}
		})
	}
}
