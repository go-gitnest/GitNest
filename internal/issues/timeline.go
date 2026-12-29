package issues

import (
	"context"
	"errors"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

const (
	Commented       = "commented"
	Referenced      = "referenced"
	CrossReferenced = "cross-referenced"
	// Linked names a pull request that linked this issue explicitly or
	// with a closing keyword, as opposed to merely mentioning it. The
	// pull-request timeline uses the same spelling from the other side.
	Linked = "linked"
)

// TimelineEvent is safe to project to a reader. Only the other end of a
// visible relationship is named. CommentNumber always belongs to the source.
type TimelineEvent struct {
	Action            string
	CreatedAt         time.Time
	ActorName         string
	From, To          string
	Owner, Repository string
	Number            int64
	CommentNumber     int
	// AssigneeName names the account an issue.assigned or
	// issue.unassigned event made or stopped making responsible. It is the
	// name recorded at the time, so it survives a later rename or deletion.
	AssigneeName string
	// ClosedByPullRequest* name the pull request whose merge closed
	// this issue, on the issue.closed event that merge produced. They
	// are blanked for a reader who cannot read the pull request's
	// repository: the closure itself is this issue's history, but the
	// identity of a private pull request is not.
	ClosedByPullRequestOwner      string
	ClosedByPullRequestRepository string
	ClosedByPullRequestNumber     int64
}

// TimelineRow includes internal keys needed for pagination and access checks.
type TimelineRow struct {
	TimelineEvent
	ID, LinkedRepositoryID string
	// ClosedByPullRequestRepositoryID is the access-check key for the
	// attribution above. It never reaches a reader.
	ClosedByPullRequestRepositoryID string
}

type TimelineInput struct {
	GetInput
	Page, PerPage int
}

type TimelinePage struct {
	Events  []TimelineEvent
	HasMore bool
}

// Timeline reads in chronological keyset batches. A private reference must
// affect neither the page boundary nor the existence of a next link.
func (s *Service) Timeline(ctx context.Context, input TimelineInput) (TimelinePage, error) {
	issue, err := s.Get(ctx, input.GetInput)
	if err != nil {
		return TimelinePage{}, err
	}
	size := input.PerPage
	if size < 1 {
		size = DefaultPageSize
	}
	size = min(size, MaxPageSize)
	page := TimelinePage{Events: make([]TimelineEvent, 0, size)}
	visible := map[string]bool{issue.RepositoryID: true}
	canRead := func(repositoryID string) (bool, error) {
		allowed, checked := visible[repositoryID]
		if checked {
			return allowed, nil
		}
		_, _, err := s.require(ctx, input.Actor, repositoryID, repository.LevelRead)
		if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForbidden) {
			return false, err
		}
		allowed = err == nil
		visible[repositoryID] = allowed
		return allowed, nil
	}
	var after *Cursor
	seen := 0
	for {
		rows, err := s.store.TimelineBatch(ctx, issue, after, MaxPageSize)
		if err != nil {
			return TimelinePage{}, err
		}
		for _, row := range rows {
			if id := row.LinkedRepositoryID; id != "" {
				allowed, err := canRead(id)
				if err != nil {
					return TimelinePage{}, err
				}
				if !allowed {
					continue
				}
			}
			if id := row.ClosedByPullRequestRepositoryID; id != "" {
				allowed, err := canRead(id)
				if err != nil {
					return TimelinePage{}, err
				}
				if !allowed {
					// The closure stays; only the private pull
					// request's identity is withheld.
					row.ClosedByPullRequestOwner = ""
					row.ClosedByPullRequestRepository = ""
					row.ClosedByPullRequestNumber = 0
				}
			}
			if seen/size+1 < input.Page {
				seen++
				continue
			}
			if len(page.Events) == size {
				page.HasMore = true
				return page, nil
			}
			page.Events = append(page.Events, row.TimelineEvent)
		}
		if len(rows) < MaxPageSize {
			return page, nil
		}
		last := rows[len(rows)-1]
		after = &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
}

// ApplyClosingReferences is the issue side of the future merge operation.
// The caller must establish a merge into the default branch. Ordinary
// writes never call this. The source is addressed by its shared number.
func (s *Service) ApplyClosingReferences(ctx context.Context, source GetInput, request audit.RequestContext) error {
	if _, _, err := s.require(ctx, source.Actor, source.RepositoryID, repository.LevelWrite); err != nil {
		return err
	}
	issue, err := s.store.Get(ctx, source.RepositoryID, source.Number)
	if err != nil {
		return err
	}
	links, err := s.store.Outgoing(ctx, issue.ID)
	if err != nil {
		return err
	}
	for _, link := range links {
		if !link.Closing || link.SourceCommentID != "" {
			continue
		}
		// An issue author's ordinary close allowance is insufficient here.
		// Check current write permission even if the actor wrote the link.
		_, _, err := s.require(ctx, source.Actor, link.TargetRepositoryID, repository.LevelWrite)
		if err == nil {
			_, err = s.Close(ctx, CloseInput{
				Actor: source.Actor, RepositoryID: link.TargetRepositoryID,
				Number: link.TargetNumber, Request: request,
			})
		}
		if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForbidden) &&
			!errors.Is(err, repository.ErrArchived) && !errors.Is(err, ErrAlreadyInState) {
			return err
		}
	}
	return nil
}
