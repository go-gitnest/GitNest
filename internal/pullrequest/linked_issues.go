package pullrequest

import (
	"context"
	"errors"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/references"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// Linked issues (W3.18): explicit sidebar links plus the issues a
// pull-request body names, and the closing that follows a merge into the
// default branch.
//
// The keyword set and its exemptions are not re-decided here.
// internal/references already parses the documented set (close, closes,
// closed, fix, fixes, fixed, resolve, resolves, resolved, case-insensitive,
// optional colon) out of prose only, so a keyword inside a code block, a
// quote, or inline code never reaches this package as a closing intent.
// What this package adds is persistence, authorization, and the merge-time
// state change.
//
// Three marks distinguish how a relationship arose, because each is
// withdrawn differently: an explicit link survives body edits and is
// removed only by unlinking; a closing keyword follows the current body;
// a plain mention is recorded for both timelines but closes nothing.
// Merging into the default branch closes exactly the still-open issues
// carrying an explicit link or a closing keyword, once, and only where
// the merging actor holds write access in the issue's repository. Every
// other case — a non-default base, a cross-repository issue the actor may
// only read, an archived repository — leaves the link recorded and the
// issue untouched.

var (
	// ErrInvalidLinkedIssue reports a link that cannot name an issue: a
	// non-positive number, or the pull request naming itself.
	ErrInvalidLinkedIssue = errors.New("the linked issue is not valid")
)

// LinkedIssue is one recorded relationship between a pull request and an
// issue, projected for a reader. Owner, Repository, Title, and State are
// display values resolved at read time; State is empty when the number
// does not (yet) belong to an issue, which a closing keyword written
// ahead of the issue legitimately produces.
type LinkedIssue struct {
	ID             string
	PullRequestID  string
	RepositoryID   string // The issue's repository.
	Owner          string
	Repository     string
	Number         int64
	Title          string
	State          string // "open", "closed", or "" when no such issue exists.
	Explicit       bool
	ClosingKeyword bool
	Referenced     bool
	CreatedBy      string
	CreatedAt      time.Time
	// ClosedAt is set only when this pull request's merge closed the
	// issue. It is the once-only marker described in migration 0034.
	ClosedAt *time.Time
}

// ClosesOnMerge reports whether this link participates in closing: an
// explicit link or a closing keyword, never a plain mention.
func (l LinkedIssue) ClosesOnMerge() bool { return l.Explicit || l.ClosingKeyword }

// LinkedTarget is one issue a pull-request body names, resolved to a
// repository. Closing distinguishes a closing keyword from a plain
// mention; both are recorded, only the former can close.
type LinkedTarget struct {
	RepositoryID string
	Number       int64
	Closing      bool
}

// StoreLinkIssue is an explicit link or unlink passed to storage. The
// service has already authorized both repositories.
type StoreLinkIssue struct {
	PullRequestID     string
	IssueRepositoryID string
	IssueNumber       int64
	ActorID           string
}

// LinkedIssueStore persists linked issues. The PostgreSQL store
// implements it; the lifecycle service asserts for it the way it does for
// the timeline, so a store without the capability fails plainly instead
// of silently dropping links.
type LinkedIssueStore interface {
	ListLinkedIssues(ctx context.Context, pullRequestID string) ([]LinkedIssue, error)
	LinkIssue(ctx context.Context, input StoreLinkIssue) (LinkedIssue, error)
	UnlinkIssue(ctx context.Context, input StoreLinkIssue) error
}

var errLinkedIssuesNotConfigured = errors.New("pull-request linked issues are not configured")

func (s *LifecycleService) linkedStore() (LinkedIssueStore, error) {
	store, ok := s.store.(LinkedIssueStore)
	if !ok {
		return nil, errLinkedIssuesNotConfigured
	}
	return store, nil
}

// WithReferences enables resolution of qualified references
// (owner/repo#123) in pull-request bodies through the shared access
// decision, mirroring issues.Service.WithReferences. Without it, only
// same-repository references are recorded, because a qualified reference
// the actor may not read must stay invisible rather than be guessed at.
func (s *LifecycleService) WithReferences(refs *references.Service) *LifecycleService {
	s.refs = refs
	return s
}

// bodyTargets resolves the issues one body names for this actor.
//
// The references service answers the qualified form through the same
// repository decision every read surface uses, so a keyword naming a
// private repository the author cannot read records nothing — the same
// invisibility the rendered text gets. Recording intent never changes
// state; closing is decided again at merge time against the merging
// actor's write access.
func (s *LifecycleService) bodyTargets(ctx context.Context, actor repository.Principal, repositoryID, body string) ([]LinkedTarget, error) {
	links, err := s.refs.Prepare(ctx, actor, repositoryID, body)
	if err != nil {
		return nil, err
	}
	if s.refs == nil {
		// Prepare on a nil service records nothing by design; the
		// same-repository form needs no lookup, so it is still parsed.
		for _, ref := range references.Extract(body) {
			if ref.SameRepository() {
				links.References = append(links.References, references.Reference{
					Number: ref.Number, Closing: ref.Closing, TargetRepositoryID: repositoryID,
				})
			}
		}
	}
	return linkedTargets(links.References), nil
}

// linkedTargets deduplicates resolved references into body targets. A
// number named both plainly and with a closing keyword is one target
// whose closing intent wins.
func linkedTargets(refs []references.Reference) []LinkedTarget {
	targets := make([]LinkedTarget, 0, len(refs))
	for _, ref := range refs {
		if ref.TargetRepositoryID == "" || ref.Number < 1 {
			continue
		}
		targets = append(targets, LinkedTarget{
			RepositoryID: ref.TargetRepositoryID, Number: ref.Number, Closing: ref.Closing,
		})
	}
	return dedupeTargets(targets)
}

func dedupeTargets(targets []LinkedTarget) []LinkedTarget {
	seen := make(map[LinkedTarget]int, len(targets))
	deduped := make([]LinkedTarget, 0, len(targets))
	for _, target := range targets {
		if target.RepositoryID == "" || target.Number < 1 {
			continue
		}
		key := LinkedTarget{RepositoryID: target.RepositoryID, Number: target.Number}
		if index, ok := seen[key]; ok {
			deduped[index].Closing = deduped[index].Closing || target.Closing
			continue
		}
		seen[key] = len(deduped)
		deduped = append(deduped, target)
	}
	return deduped
}

// ListLinkedIssues returns the issues linked to a pull request for this
// reader: explicit links and closing keywords, not plain mentions. A
// linked issue in a repository the reader cannot read is omitted
// entirely, so the sidebar cannot disclose a private repository's issue
// numbers, titles, or existence.
func (s *LifecycleService) ListLinkedIssues(ctx context.Context, input GetInput) ([]LinkedIssue, error) {
	if _, _, err := s.require(ctx, input.Actor, input.RepositoryID, repository.LevelRead); err != nil {
		return nil, err
	}
	pr, err := s.store.Get(ctx, input.RepositoryID, input.Number)
	if err != nil {
		return nil, err
	}
	store, err := s.linkedStore()
	if err != nil {
		return nil, err
	}
	links, err := store.ListLinkedIssues(ctx, pr.ID)
	if err != nil {
		return nil, err
	}
	visible := map[string]bool{pr.RepositoryID: true}
	linked := make([]LinkedIssue, 0, len(links))
	for _, link := range links {
		if !link.ClosesOnMerge() {
			continue
		}
		allowed, checked := visible[link.RepositoryID]
		if !checked {
			_, _, err := s.require(ctx, input.Actor, link.RepositoryID, repository.LevelRead)
			if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForbidden) {
				return nil, err
			}
			allowed = err == nil
			visible[link.RepositoryID] = allowed
		}
		if allowed {
			linked = append(linked, link)
		}
	}
	return linked, nil
}

// LinkIssueInput is a sidebar link request. The issue is addressed by
// repository and number, the same pair the body forms resolve to.
type LinkIssueInput struct {
	Actor             repository.Principal
	RepositoryID      string
	Number            int64
	IssueRepositoryID string
	IssueNumber       int64
	Request           audit.RequestContext
}

// UnlinkIssueInput removes an explicit link. A closing keyword in the
// body is unaffected: it is withdrawn by editing the body, so unlinking
// a keyword-only relationship reports not-found rather than pretending
// the keyword stopped applying.
type UnlinkIssueInput = LinkIssueInput

// LinkIssue records an explicit link. It requires write access to the
// pull request's repository — the sidebar is a maintainer surface, while
// a contributor without write links through a closing keyword in the
// body — and read access to the issue's repository. A private issue
// repository, a missing issue, and a number belonging to a pull request
// are all the same not-found, so the operation is not an existence
// oracle. Linking is idempotent.
func (s *LifecycleService) LinkIssue(ctx context.Context, input LinkIssueInput) (LinkedIssue, error) {
	pr, store, err := s.authorizeLinkChange(ctx, input)
	if err != nil {
		return LinkedIssue{}, err
	}
	return store.LinkIssue(ctx, StoreLinkIssue{
		PullRequestID: pr.ID, IssueRepositoryID: input.IssueRepositoryID,
		IssueNumber: input.IssueNumber, ActorID: input.Actor.UserID,
	})
}

// UnlinkIssue removes the explicit mark. The row survives while a
// closing keyword or a plain mention in the body still names the issue.
func (s *LifecycleService) UnlinkIssue(ctx context.Context, input UnlinkIssueInput) error {
	pr, store, err := s.authorizeLinkChange(ctx, input)
	if err != nil {
		return err
	}
	return store.UnlinkIssue(ctx, StoreLinkIssue{
		PullRequestID: pr.ID, IssueRepositoryID: input.IssueRepositoryID,
		IssueNumber: input.IssueNumber, ActorID: input.Actor.UserID,
	})
}

func (s *LifecycleService) authorizeLinkChange(ctx context.Context, input LinkIssueInput) (PullRequest, LinkedIssueStore, error) {
	if input.IssueNumber < 1 || input.IssueRepositoryID == "" {
		return PullRequest{}, nil, ErrInvalidLinkedIssue
	}
	// Write on the pull request's repository first, so a caller who may
	// not see it learns nothing about the issue side either. A private
	// repository is not-found; a visible one the actor may only read is
	// forbidden, which discloses nothing they do not already know.
	if _, _, err := s.require(ctx, input.Actor, input.RepositoryID, repository.LevelWrite); err != nil {
		return PullRequest{}, nil, err
	}
	if input.Actor.IsAnonymous() {
		return PullRequest{}, nil, ErrForbidden
	}
	pr, err := s.store.Get(ctx, input.RepositoryID, input.Number)
	if err != nil {
		return PullRequest{}, nil, err
	}
	if pr.State == StateMerged {
		// Closing was applied exactly once at merge time. A link added
		// afterwards would promise a close that can never happen.
		return PullRequest{}, nil, ErrAlreadyMerged
	}
	if input.IssueRepositoryID == pr.RepositoryID && input.IssueNumber == pr.Number {
		return PullRequest{}, nil, ErrInvalidLinkedIssue
	}
	if input.IssueRepositoryID != pr.RepositoryID {
		if _, _, err := s.require(ctx, input.Actor, input.IssueRepositoryID, repository.LevelRead); err != nil {
			// Both refusals collapse to not-found on the target side:
			// whether the repository is private or absent is exactly
			// what must not be disclosed.
			if errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) {
				return PullRequest{}, nil, ErrNotFound
			}
			return PullRequest{}, nil, err
		}
	}
	store, err := s.linkedStore()
	if err != nil {
		return PullRequest{}, nil, err
	}
	return pr, store, nil
}
