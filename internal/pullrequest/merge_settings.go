package pullrequest

import (
	"context"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

const actionMergeMethodsUpdated = "repo.merge_methods_updated"

// AllowedMergeMethods is the repository-wide merge policy. New and existing
// repositories start with merge commits enabled, preserving the W3.12 default.
// A repository admin may disable all methods.
type AllowedMergeMethods struct {
	MergeCommit bool
	Squash      bool
	Rebase      bool
}

func (m AllowedMergeMethods) selectMethod(requested MergeMethod) (MergeMethod, error) {
	switch requested {
	case "":
		// Prefer the historical default when enabled. Otherwise use the
		// first enabled method in merge, squash, rebase order.
		switch {
		case m.MergeCommit:
			return MergeMethodCommit, nil
		case m.Squash:
			return MergeMethodSquash, nil
		case m.Rebase:
			return MergeMethodRebase, nil
		}
	case MergeMethodCommit:
		if m.MergeCommit {
			return requested, nil
		}
	case MergeMethodSquash:
		if m.Squash {
			return requested, nil
		}
	case MergeMethodRebase:
		if m.Rebase {
			return requested, nil
		}
	default:
		return "", ErrUnsupportedMergeMethod
	}
	return "", ErrMergeMethodDisabled
}

type SetAllowedMergeMethodsInput struct {
	Actor        repository.Principal
	RepositoryID string
	Methods      AllowedMergeMethods
	Request      audit.RequestContext
}

type StoreSetAllowedMergeMethods struct {
	RepositoryID string
	Methods      AllowedMergeMethods
	Event        audit.Event
}

func (s *MergeService) GetAllowedMergeMethods(ctx context.Context, actor repository.Principal, repositoryID string) (AllowedMergeMethods, error) {
	repo, _, err := requireRepository(ctx, s.access, actor, repositoryID, repository.LevelRead)
	if err != nil {
		return AllowedMergeMethods{}, err
	}
	return s.store.GetAllowedMergeMethods(ctx, repo.ID)
}

func (s *MergeService) SetAllowedMergeMethods(ctx context.Context, input SetAllowedMergeMethodsInput) (AllowedMergeMethods, error) {
	repo, _, err := requireRepository(ctx, s.access, input.Actor, input.RepositoryID, repository.LevelAdmin)
	if err != nil {
		return AllowedMergeMethods{}, err
	}
	actorID, kind, address, agent := audit.Actor(input.Actor.UserID, input.Actor.IsInstanceAdmin, input.Request)
	return s.store.SetAllowedMergeMethods(ctx, StoreSetAllowedMergeMethods{
		RepositoryID: repo.ID, Methods: input.Methods,
		Event: audit.Event{
			Action: actionMergeMethodsUpdated, ActorID: actorID, ActorKind: kind,
			ScopeType: audit.ScopeRepository, ScopeID: repo.ID,
			SubjectType: audit.SubjectRepository, SubjectID: repo.ID,
			SourceAddress: address, UserAgent: agent,
			Detail: map[string]any{
				"merge": input.Methods.MergeCommit, "squash": input.Methods.Squash, "rebase": input.Methods.Rebase,
			},
		},
	})
}
