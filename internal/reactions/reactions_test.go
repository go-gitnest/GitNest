package reactions

import (
	"context"
	"errors"
	"testing"

	"github.com/go-gitnest/GitNest/internal/repository"
)

type access struct{ level repository.Level }

func (a access) Require(context.Context, repository.Principal, string, repository.Level) (repository.Repository, repository.Level, error) {
	if a.level == repository.LevelNone {
		return repository.Repository{}, 0, repository.ErrNotFound
	}
	return repository.Repository{}, a.level, nil
}

type store struct {
	active bool
	calls  int
}

func (s *store) Toggle(context.Context, StoreToggle) (bool, error) {
	s.calls++
	s.active = !s.active
	return s.active, nil
}
func (s *store) List(context.Context, Target, string) ([]Reaction, error) {
	if s.active {
		return []Reaction{{Emoji: "heart", Count: 1, Reacted: true}}, nil
	}
	return nil, nil
}
func TestToggleIsIdempotentAndUnknownEmojiRefused(t *testing.T) {
	st := &store{}
	svc := NewService(access{repository.LevelRead}, st)
	actor := repository.User("u", false)
	in := ToggleInput{Actor: actor, Target: Target{RepositoryID: "r", IssueID: "i", Kind: TargetIssue}, Emoji: "heart"}
	if _, err := svc.Toggle(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Toggle(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	denied := NewService(access{repository.LevelNone}, st)
	if _, err := denied.Toggle(t.Context(), in); !errors.Is(err, ErrNotFound) {
		t.Fatalf("private write: %v", err)
	}
	if _, err := denied.List(t.Context(), actor, in.Target); !errors.Is(err, ErrNotFound) {
		t.Fatalf("private read: %v", err)
	}
	if st.calls != 2 || st.active {
		t.Fatalf("toggle state=%v calls=%d", st.active, st.calls)
	}
	if _, err := svc.Toggle(context.Background(), ToggleInput{Actor: actor, Target: in.Target, Emoji: "party"}); !errors.Is(err, ErrUnknownEmoji) {
		t.Fatalf("unknown=%v", err)
	}
	if _, err := svc.Toggle(context.Background(), ToggleInput{Actor: repository.Anonymous(), Target: in.Target, Emoji: "heart"}); !errors.Is(err, ErrAnonymous) {
		t.Fatalf("anonymous=%v", err)
	}
}
