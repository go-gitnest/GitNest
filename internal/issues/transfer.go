package issues

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/references"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type TransferStore interface {
	Transfer(context.Context, StoreTransfer) (Transfer, error)
	Moved(context.Context, string, int64) (Transfer, error)
}

type TransferInput struct {
	Actor                   repository.Principal
	RepositoryID            string
	Number                  int64
	DestinationRepositoryID string
	Request                 audit.RequestContext
}

type StoreTransfer struct {
	IssueID, SourceRepositoryID string
	SourceNumber                int64
	DestinationRepositoryID     string
	Event                       audit.Event
}

// Transfer carries the updated issue on a move. For a redirect only its
// repository ID and number are needed, so Moved never loads its text.
type Transfer struct {
	Issue            Issue
	Destination      repository.Repository
	DestinationOwner string
}

func (t Transfer) Path() string {
	return "/" + t.DestinationOwner + "/" + t.Destination.Name + "/issues/" + strconv.FormatInt(t.Issue.Number, 10)
}

// DestinationID translates the owner/repo supplied by either HTTP surface.
// Transfer itself checks both permissions even for callers holding an ID.
func DestinationID(ctx context.Context, actor repository.Principal, name string, owners references.Owners, repos interface {
	Resolve(context.Context, repository.Principal, string, string) (repository.Repository, repository.Level, error)
}) (string, error) {
	owner, repo, ok := strings.Cut(strings.TrimSpace(name), "/")
	if !ok || owner == "" || repository.ValidateName(repo) != nil {
		return "", ErrNotFound
	}
	account, err := owners.OwnerByUsername(ctx, owner)
	if errors.Is(err, identity.ErrInvalidCredentials) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	found, _, err := repos.Resolve(ctx, actor, account.ID, repo)
	if errors.Is(err, repository.ErrNotFound) {
		return "", ErrNotFound
	}
	return found.ID, err
}

func (s *Service) Transfer(ctx context.Context, input TransferInput) (Transfer, error) {
	if input.Actor.IsAnonymous() {
		return Transfer{}, ErrForbidden
	}
	if _, _, err := s.require(ctx, input.Actor, input.RepositoryID, repository.LevelWrite); err != nil {
		return Transfer{}, err
	}
	destination, _, err := s.require(ctx, input.Actor, input.DestinationRepositoryID, repository.LevelRead)
	if err != nil {
		return Transfer{}, err
	}
	if destination.Archived {
		return Transfer{}, ErrForbidden
	}
	if destination.ID == input.RepositoryID {
		return Transfer{}, ErrNoChange
	}
	issue, err := s.store.Get(ctx, input.RepositoryID, input.Number)
	if err != nil {
		return Transfer{}, err
	}
	event := s.event(input.Actor, audit.ActionIssueTransferred, input.Request)
	event.ScopeID, event.SubjectID = issue.ID, issue.ID
	event.Detail = map[string]any{
		"from_repository_id": issue.RepositoryID, "repository_id": issue.RepositoryID, "from_number": issue.Number,
		"to_repository_id": destination.ID,
	}
	moved, err := s.store.Transfer(ctx, StoreTransfer{
		IssueID: issue.ID, SourceRepositoryID: issue.RepositoryID, SourceNumber: issue.Number,
		DestinationRepositoryID: destination.ID, Event: event,
	})
	if err != nil {
		return Transfer{}, err
	}
	moved.Destination = destination
	return moved, nil
}

// Moved requires current read access at both ends before disclosing a path.
func (s *Service) Moved(ctx context.Context, input GetInput) (Transfer, error) {
	if _, _, err := s.require(ctx, input.Actor, input.RepositoryID, repository.LevelRead); err != nil {
		return Transfer{}, err
	}
	moved, err := s.store.Moved(ctx, input.RepositoryID, input.Number)
	if err != nil {
		return Transfer{}, err
	}
	destination, _, err := s.require(ctx, input.Actor, moved.Issue.RepositoryID, repository.LevelRead)
	if err != nil {
		return Transfer{}, err
	}
	moved.Destination = destination
	return moved, nil
}
