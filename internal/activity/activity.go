// Package activity exposes the repository and organization activity feeds.
//
// The feed is a read projection of the append-only audit ledger. It does not
// create a second event stream, so every surface sees the same record and the
// same database ordering.
package activity

import (
	"context"
	"errors"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
)

const (
	DefaultPageSize = 30
	MaxPageSize     = 100
)

// Event is the public activity projection of an audit record.
type Event struct {
	ID          string          `json:"id"`
	Type        string          `json:"type"`
	Actor       string          `json:"actor,omitempty"`
	ActorKind   audit.ActorKind `json:"actor_kind"`
	SubjectType string          `json:"subject_type"`
	SubjectID   string          `json:"subject_id,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	Detail      map[string]any  `json:"detail,omitempty"`
}

// Page is one offset-paginated feed page. The extra row is used only to report
// whether a next page exists, and is never returned to the caller.
type Page struct {
	Events  []Event `json:"-"`
	HasMore bool    `json:"-"`
}

// Reader is the storage projection needed by the service.
type Reader interface {
	ForRepository(context.Context, string, int, int) ([]audit.Entry, bool, error)
	ForOrganization(context.Context, string, int, int) ([]audit.Entry, bool, error)
}

// RepositoryAccess is the shared repository authorization service.
type RepositoryAccess interface {
	Require(context.Context, repository.Principal, string, repository.Level) (repository.Repository, repository.Level, error)
}

// OrganizationAccess is the shared organization membership service.
type OrganizationAccess interface {
	RequireMember(context.Context, repository.Principal, string) error
}

type Service struct {
	reader Reader
	repos  RepositoryAccess
	orgs   OrganizationAccess
}

func NewService(reader Reader, repos RepositoryAccess, orgs OrganizationAccess) (*Service, error) {
	if reader == nil || repos == nil || orgs == nil {
		return nil, errors.New("activity needs its reader and access services")
	}
	return &Service{reader: reader, repos: repos, orgs: orgs}, nil
}

// RepositoryEvents returns events after applying the repository read decision.
func (s *Service) RepositoryEvents(ctx context.Context, actor repository.Principal, repositoryID string, limit, offset int) (Page, error) {
	if _, _, err := s.repos.Require(ctx, actor, repositoryID, repository.LevelRead); err != nil {
		return Page{}, err
	}
	limit = normalizeLimit(limit)
	if offset < 0 {
		offset = 0
	}
	entries, more, err := s.reader.ForRepository(ctx, repositoryID, limit, offset)
	if err != nil {
		return Page{}, err
	}
	return Page{Events: entriesToEvents(entries), HasMore: more}, nil
}

// OrganizationEvents returns events after requiring current organization
// membership. Private organization activity never falls back to public profile
// visibility.
func (s *Service) OrganizationEvents(ctx context.Context, actor repository.Principal, organizationID string, limit, offset int) (Page, error) {
	if err := s.orgs.RequireMember(ctx, actor, organizationID); err != nil {
		return Page{}, err
	}
	limit = normalizeLimit(limit)
	if offset < 0 {
		offset = 0
	}
	entries, more, err := s.reader.ForOrganization(ctx, organizationID, limit, offset)
	if err != nil {
		return Page{}, err
	}
	return Page{Events: entriesToEvents(entries), HasMore: more}, nil
}

func normalizeLimit(limit int) int {
	if limit < 1 {
		return DefaultPageSize
	}
	if limit > MaxPageSize {
		return MaxPageSize
	}
	return limit
}

func entriesToEvents(entries []audit.Entry) []Event {
	out := make([]Event, 0, len(entries))
	for _, entry := range entries {
		out = append(out, Event{
			ID: entry.ID, Type: entry.Action, Actor: entry.ActorName,
			ActorKind: audit.ActorKind(entry.ActorKind), SubjectType: entry.SubjectType,
			SubjectID: entry.SubjectID, CreatedAt: entry.CreatedAt.UTC(), Detail: entry.Detail,
		})
	}
	return out
}
