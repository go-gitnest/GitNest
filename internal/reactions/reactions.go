// Package reactions owns the fixed emoji reaction set and idempotent toggles.
package reactions

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

type TargetKind string

const (
	TargetIssue   TargetKind = "issue"
	TargetComment TargetKind = "comment"
)

// Allowlist follows GitHub's common reaction names while keeping storage bounded.
func Emojis() []string {
	return []string{"+1", "-1", "laugh", "hooray", "confused", "heart", "rocket", "eyes"}
}

var (
	ErrAnonymous    = errors.New("reacting requires a signed-in account")
	ErrForbidden    = errors.New("you may not react to this content")
	ErrNotFound     = errors.New("the reaction target does not exist")
	ErrUnknownEmoji = errors.New("that emoji is not allowed")
)

type Target struct {
	RepositoryID, IssueID, CommentID string
	Kind                             TargetKind
}
type Reaction struct {
	Emoji   string
	Count   int
	Reacted bool
}
type ToggleInput struct {
	Actor  repository.Principal
	Target Target
	Emoji  string
}

type AccessService interface {
	Require(context.Context, repository.Principal, string, repository.Level) (repository.Repository, repository.Level, error)
}
type Store interface {
	Toggle(context.Context, StoreToggle) (bool, error)
	List(context.Context, Target, string) ([]Reaction, error)
}
type StoreToggle struct {
	Target            Target
	UserID, Emoji, ID string
}

type Service struct {
	access AccessService
	store  Store
}

func NewService(access AccessService, store Store) *Service {
	return &Service{access: access, store: store}
}

func ValidEmoji(emoji string) bool { return slices.Contains(Emojis(), strings.TrimSpace(emoji)) }

func (s *Service) authorize(ctx context.Context, actor repository.Principal, t Target, write bool) error {
	if t.IssueID == "" || (t.Kind != TargetIssue && t.Kind != TargetComment) || (t.Kind == TargetComment) != (t.CommentID != "") {
		return ErrNotFound
	}
	repo, _, err := s.access.Require(ctx, actor, t.RepositoryID, repository.LevelRead)
	if errors.Is(err, repository.ErrForbidden) {
		return ErrForbidden
	}
	if errors.Is(err, repository.ErrNotFound) {
		return ErrNotFound
	}
	if err == nil && write && repo.Archived {
		return ErrForbidden
	}
	return err
}

func (s *Service) List(ctx context.Context, actor repository.Principal, target Target) ([]Reaction, error) {
	if err := s.authorize(ctx, actor, target, false); err != nil {
		return nil, err
	}
	return s.store.List(ctx, target, actor.UserID)
}

func (s *Service) Toggle(ctx context.Context, input ToggleInput) ([]Reaction, error) {
	if input.Actor.IsAnonymous() {
		return nil, ErrAnonymous
	}
	if err := s.authorize(ctx, input.Actor, input.Target, true); err != nil {
		return nil, err
	}
	emoji := strings.TrimSpace(input.Emoji)
	if !ValidEmoji(emoji) {
		return nil, ErrUnknownEmoji
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}
	_, err = s.store.Toggle(ctx, StoreToggle{Target: input.Target, UserID: input.Actor.UserID, Emoji: emoji, ID: id.String()})
	if err != nil {
		return nil, err
	}
	return s.store.List(ctx, input.Target, input.Actor.UserID)
}
