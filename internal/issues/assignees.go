package issues

import (
	"context"
	"errors"
	"strings"

	"github.com/go-gitnest/GitNest/internal/assignees"
	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identifier"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// Assignees (W2.5b).
//
// # Who may be assigned: the strict rule
//
// Only an account with an **explicit** grant on the repository — owner,
// direct collaborator, organization member, or team member through a team
// grant, including explicit access inherited from a fork's upstream. A
// stranger who can read a public repository may not be assigned. That is
// narrower than the parity line's "current read access" and is the
// maintainer's recorded decision; the predicate itself lives in
// `internal/assignees`, which also owns the cleanup when access is revoked.
//
// # Who may assign: write, with no author allowance
//
// Assignment is issue metadata, so it follows the label-attachment rule
// (W2.4): repository **write**, and no allowance for the issue's author.
// Reading the assignee list needs repository read, like every other part of
// an issue.
//
// # Templates
//
// A template's `assignees:` names are applied at creation through
// CreateInput.TemplateAssignees. Ineligible or unknown names are skipped and
// never block creation; eligible names are assigned even when the creator
// could not assign by hand, because the template is the repository's own
// routing decision. Eligibility itself is not relaxed for templates.

// Assignee is one account assigned to an issue.
type Assignee = assignees.Assignee

// MaxAssignees bounds how many accounts one issue may be assigned to.
const MaxAssignees = assignees.MaxAssignees

var (
	// ErrAssigneeIneligible reports an account with no explicit grant on the
	// repository. Public read access alone does not qualify.
	ErrAssigneeIneligible = assignees.ErrIneligible
	// ErrTooManyAssignees reports an issue already at MaxAssignees.
	ErrTooManyAssignees = assignees.ErrTooMany
	// ErrNotAssigned reports removing an assignment that does not exist.
	ErrNotAssigned = assignees.ErrNotAssigned
)

// StoreAssign is one assignment for the store to apply with its record.
type StoreAssign struct {
	IssueID      string
	RepositoryID string
	UserID       string
	Event        audit.Event
}

// AssignInput is a request to assign an account to an issue.
type AssignInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	// UserID is the account to assign. Eligibility is decided by the store
	// inside the assigning transaction, against the explicit grants as they
	// stand at that moment.
	UserID  string
	Request audit.RequestContext
}

// Assign assigns an account to an issue, requiring repository write.
//
// It reports whether the assignment is new, so a transport can answer 201 or
// 200 and assigning twice is idempotent rather than a conflict — the same
// shape label attachment has. An account without an explicit grant is
// ErrAssigneeIneligible, however readable the repository is.
func (s *Service) Assign(ctx context.Context, input AssignInput) ([]Assignee, bool, error) {
	if input.UserID == "" {
		return nil, false, ErrAssigneeIneligible
	}
	issue, err := s.authorizeMetadata(ctx, input.Actor, input.RepositoryID, input.Number)
	if err != nil {
		return nil, false, err
	}
	event := s.event(input.Actor, audit.ActionIssueAssigned, input.Request)
	event.ScopeID, event.SubjectType, event.SubjectID = issue.ID, audit.SubjectAccount, input.UserID
	_, inserted, err := s.store.AssignAssignee(ctx, StoreAssign{
		IssueID: issue.ID, RepositoryID: input.RepositoryID, UserID: input.UserID, Event: event,
	})
	if err != nil {
		return nil, false, mapAssigneeError(err)
	}
	assignees, err := s.store.ListAssignees(ctx, issue.ID)
	return assignees, inserted, err
}

// UnassignInput is a request to remove an assignment.
type UnassignInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	UserID       string
	Request      audit.RequestContext
}

// Unassign removes an assignment, requiring repository write. Removing an
// assignment that does not exist is ErrNotAssigned.
func (s *Service) Unassign(ctx context.Context, input UnassignInput) ([]Assignee, error) {
	issue, err := s.authorizeMetadata(ctx, input.Actor, input.RepositoryID, input.Number)
	if err != nil {
		return nil, err
	}
	event := s.event(input.Actor, audit.ActionIssueUnassigned, input.Request)
	event.ScopeID, event.SubjectType, event.SubjectID = issue.ID, audit.SubjectAccount, input.UserID
	if err := s.store.UnassignAssignee(ctx, StoreAssign{
		IssueID: issue.ID, RepositoryID: input.RepositoryID, UserID: input.UserID, Event: event,
	}); err != nil {
		return nil, mapAssigneeError(err)
	}
	return s.store.ListAssignees(ctx, issue.ID)
}

// AssigneesInput is a request for one issue's assignees.
type AssigneesInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
}

// Assignees returns an issue's assignees, requiring repository read.
func (s *Service) Assignees(ctx context.Context, input AssigneesInput) ([]Assignee, error) {
	issue, err := s.Get(ctx, GetInput{Actor: input.Actor, RepositoryID: input.RepositoryID, Number: input.Number})
	if err != nil {
		return nil, err
	}
	return s.store.ListAssignees(ctx, issue.ID)
}

// authorizeMetadata resolves an issue for a metadata change: repository
// write, then the issue. The repository is checked first so a caller with no
// access gets the repository refusal before the issue is looked up, as
// authorizeChange does; unlike authorizeChange there is no author allowance.
func (s *Service) authorizeMetadata(ctx context.Context, actor repository.Principal, repositoryID string, number int64) (Issue, error) {
	if _, _, err := s.require(ctx, actor, repositoryID, repository.LevelWrite); err != nil {
		return Issue{}, err
	}
	return s.store.Get(ctx, repositoryID, number)
}

// dedupeUsernames folds and de-duplicates a template's assignee names,
// keeping the first spelling of each. A template that names one account
// twice, in two casings, means one assignment.
func dedupeUsernames(names []string) []string {
	seen := map[string]bool{}
	var deduped []string
	for _, name := range names {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" || seen[identifier.Fold(trimmed)] {
			continue
		}
		seen[identifier.Fold(trimmed)] = true
		deduped = append(deduped, trimmed)
	}
	return deduped
}

func mapAssigneeError(err error) error {
	if errors.Is(err, assignees.ErrIssueNotFound) {
		return ErrNotFound
	}
	return err
}
