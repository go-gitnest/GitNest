package pullrequest

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/go-gitnest/GitNest/internal/repository"
)

type SuggestionApplyError string

func (e SuggestionApplyError) Error() string { return string(e) }

const (
	ErrStaleSuggestion        SuggestionApplyError = "a selected suggestion is stale or no longer exists"
	ErrOverlappingSuggestions SuggestionApplyError = "selected suggestions overlap in the same file"
)

// SuggestionSelection identifies a block in a particular version of a stored
// comment. An edit can change both the block's position and its replacement.
type SuggestionSelection struct {
	CommentID      string
	CommentVersion int
	StartOffset    int
}

type ReviewSuggestion struct {
	Selection     SuggestionSelection
	ThreadID      string
	Anchor        ReviewAnchor
	DiffVersionID string
	Block         SuggestionBlock
	Stale         bool
	target        suggestionTarget
}

type suggestionTarget struct {
	path      string
	startLine int
	endLine   int
}

// SuggestionReplacement replaces the inclusive range of lines in Path on
// the plan's head revision. The replacement uses LF to delimit lines.
type SuggestionReplacement struct {
	Path        string
	StartLine   int
	EndLine     int
	Replacement string
}

// SuggestionPlan is tied to the head snapshot that was checked. Replacements
// are ordered by path and then descending line number so earlier operations
// leave the coordinates of later operations intact.
type SuggestionPlan struct {
	Revision     DiffRevision
	Replacements []SuggestionReplacement
}

type ApplyReviewSuggestionsInput struct {
	GetInput
	Selections []SuggestionSelection
}

// ListReviewSuggestions derives suggestions from the visible review comments
// and checks their anchors against the current comparison.
func (s *LifecycleService) ListReviewSuggestions(ctx context.Context, input GetInput) ([]ReviewSuggestion, error) {
	_, suggestions, err := s.reviewSuggestions(ctx, input)
	return suggestions, err
}

// ApplyReviewSuggestions re-reads the selected blocks and prepares edits for
// the caller to apply to the checked revision.
func (s *LifecycleService) ApplyReviewSuggestions(ctx context.Context, input ApplyReviewSuggestionsInput) (SuggestionPlan, error) {
	revision, suggestions, err := s.reviewSuggestions(ctx, input.GetInput)
	if err != nil {
		return SuggestionPlan{}, err
	}
	if len(input.Selections) == 0 {
		return SuggestionPlan{}, ErrNoChange
	}
	bySelection := make(map[SuggestionSelection]ReviewSuggestion, len(suggestions))
	for _, suggestion := range suggestions {
		bySelection[suggestion.Selection] = suggestion
	}
	replacements := make([]SuggestionReplacement, 0, len(input.Selections))
	for _, selection := range input.Selections {
		suggestion, ok := bySelection[selection]
		if !ok || suggestion.Stale {
			return SuggestionPlan{}, ErrStaleSuggestion
		}
		replacements = append(replacements, SuggestionReplacement{
			Path: suggestion.target.path, StartLine: suggestion.target.startLine, EndLine: suggestion.target.endLine,
			Replacement: suggestion.Block.Replacement,
		})
	}
	return planSuggestionReplacements(revision, replacements)
}

func planSuggestionReplacements(revision DiffRevision, replacements []SuggestionReplacement) (SuggestionPlan, error) {
	slices.SortFunc(replacements, func(a, b SuggestionReplacement) int {
		if order := cmp.Compare(a.Path, b.Path); order != 0 {
			return order
		}
		return cmp.Compare(b.StartLine, a.StartLine)
	})
	for i := 1; i < len(replacements); i++ {
		previous, current := replacements[i-1], replacements[i]
		if current.Path == previous.Path && current.EndLine >= previous.StartLine {
			return SuggestionPlan{}, ErrOverlappingSuggestions
		}
	}
	return SuggestionPlan{Revision: revision, Replacements: replacements}, nil
}

func (s *LifecycleService) reviewSuggestions(ctx context.Context, input GetInput) (DiffRevision, []ReviewSuggestion, error) {
	pr, err := s.getForDiffHistory(ctx, input)
	if err != nil {
		return DiffRevision{}, nil, err
	}
	store, ok := s.store.(ReviewThreadStore)
	if !ok {
		return DiffRevision{}, nil, errReviewThreadStore
	}
	threads, err := store.ListReviewThreads(ctx, pr.ID, false)
	if err != nil {
		return DiffRevision{}, nil, err
	}
	var suggestions []ReviewSuggestion
	var comparison Comparison
	compared := false
	for _, thread := range threads {
		first := len(suggestions)
		for _, comment := range thread.Comments {
			if comment.DeletedAt != nil {
				continue
			}
			for _, block := range ParseSuggestions(comment.Body) {
				suggestions = append(suggestions, ReviewSuggestion{
					Selection: SuggestionSelection{CommentID: comment.ID, CommentVersion: comment.Version, StartOffset: block.StartOffset},
					ThreadID:  thread.ID, Anchor: thread.Anchor, DiffVersionID: thread.DiffVersionID, Block: block, Stale: true,
				})
			}
		}
		if len(suggestions) == first || thread.Outdated || thread.DiffVersionID == "" ||
			thread.AnchorFingerprint == "" || !thread.Anchor.valid() {
			continue
		}
		if !compared {
			comparison, err = s.currentSuggestionComparison(ctx, input.Actor, pr)
			if err != nil {
				return DiffRevision{}, nil, err
			}
			compared = true
		}
		evidence := comparisonAnchorEvidence(comparison, thread.Anchor)
		if evidence.headPath == "" || !anchorFingerprintsMatch(thread.AnchorFingerprint, evidence.fingerprint) {
			continue
		}
		for i := first; i < len(suggestions); i++ {
			suggestions[i].Stale = false
			suggestions[i].target = suggestionTarget{
				path: evidence.headPath, startLine: evidence.headFirstLine,
				endLine: evidence.headFirstLine + (thread.Anchor.Line - thread.Anchor.firstLine()),
			}
		}
	}
	return currentDiffRevision(pr), suggestions, nil
}

func (s *LifecycleService) currentSuggestionComparison(ctx context.Context, actor repository.Principal, pr PullRequest) (Comparison, error) {
	if s.comparison == nil || pr.DiffVersionID == "" {
		return Comparison{}, nil
	}
	comparison, err := s.comparison.Compare(ctx, CompareInput{
		Actor: actor, BaseRepositoryID: pr.RepositoryID, HeadRepositoryID: pr.HeadRepositoryID,
		BaseRef: pr.BaseRef, HeadRef: pr.HeadRef, PullRequestID: pr.ID, ReadOnly: true,
	})
	if errors.Is(err, ErrNotFound) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return Comparison{}, err
	}
	// A suggestion is stale when the live refs have advanced beyond the
	// recorded snapshot or the current file content cannot be verified.
	if err != nil || comparison.BaseOID != pr.ResolvedBaseOID || comparison.HeadOID != pr.ResolvedHeadOID {
		return Comparison{}, nil
	}
	return comparison, nil
}
