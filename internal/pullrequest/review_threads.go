package pullrequest

import (
	"context"
	"errors"
	"math"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

type DiffSide string

const (
	DiffSideLeft  DiffSide = "left"
	DiffSideRight DiffSide = "right"
)

var (
	ErrAnonymousReviewComment = errors.New("changing a review thread requires a signed-in account")
	ErrInvalidReviewAnchor    = errors.New("a review anchor requires a repository-relative path, a diff side, a positive line or line range, and a head object ID")
	ErrInvalidReviewComment   = errors.New("a review comment must contain valid UTF-8 text without NUL and at most 65536 characters")
	ErrReviewCommentDeleted   = errors.New("the review comment has been deleted")
	errReviewThreadStore      = errors.New("pull-request review thread store is not configured")
)

const (
	actionThreadResolved   = "pull_request.thread_resolved"
	actionThreadUnresolved = "pull_request.thread_unresolved"
)

// ReviewAnchor identifies an inclusive range on the left (old) or right (new)
// side of the diff. A zero StartLine anchors just Line. HeadOID identifies the
// head shown when the thread was started.
type ReviewAnchor struct {
	FilePath  string
	Side      DiffSide
	StartLine int `json:",omitempty"`
	Line      int
	HeadOID   string
}

func (a ReviewAnchor) firstLine() int {
	if a.StartLine == 0 {
		return a.Line
	}
	return a.StartLine
}

type ReviewThread struct {
	ID            string
	PullRequestID string
	Anchor        ReviewAnchor
	// AnchorFingerprint is server-derived line evidence kept beside the public
	// path/side/line anchor. It prevents a same-number replacement from being
	// silently treated as the original line.
	AnchorFingerprint string `json:"-"`
	// DiffVersionID and DiffVersion preserve the comparison the reviewer saw.
	// Outdated is computed atomically when the lifecycle comparison changes.
	DiffVersionID string
	DiffVersion   DiffVersion
	Outdated      bool
	CreatedAt     time.Time
	ResolvedAt    *time.Time
	ResolvedBy    string
	Comments      []ReviewComment
}

func (t ReviewThread) IsResolved() bool { return t.ResolvedAt != nil }

// ReviewComment includes a tombstone after deletion. The thread always owns
// the anchor, so even deletion of the first comment preserves the discussion.
type ReviewComment struct {
	ID        string
	ThreadID  string
	AuthorID  string
	Body      string
	CreatedAt time.Time
	EditedAt  *time.Time
	DeletedAt *time.Time
	DeletedBy string
	Version   int
	// Comment anchors belong to their thread. These fields mirror the thread
	// result so a comment-level API can collapse outdated comments without
	// reloading its parent thread.
	DiffVersionID string
	DiffVersion   DiffVersion
	Outdated      bool
}

type StoreCreateReviewThread struct {
	ThreadID          string
	PullRequestID     string
	Anchor            ReviewAnchor
	Comment           ReviewComment
	ExpectedVersion   int
	DiffVersionID     string
	AnchorFingerprint string
}

type StoreEditReviewComment struct {
	PullRequestID   string
	CommentID       string
	Body            string
	ExpectedVersion int
}

type StoreDeleteReviewComment struct {
	PullRequestID string
	CommentID     string
	ActorID       string
	Event         audit.Event
}

type StoreSetReviewThreadResolution struct {
	PullRequestID string
	ThreadID      string
	ActorID       string
	Resolved      bool
	Event         audit.Event
}

// ReviewThreadStore persists discussion scoped to a pull request. Thread
// creation and its first comment are atomic. Resolution and deletion events
// are recorded in the same transaction as the changes they describe.
type ReviewThreadStore interface {
	CreateReviewThread(context.Context, StoreCreateReviewThread) (ReviewThread, error)
	ListReviewThreads(ctx context.Context, pullRequestID string, unresolvedOnly bool) ([]ReviewThread, error)
	CreateReviewReply(ctx context.Context, pullRequestID string, comment ReviewComment) (ReviewComment, error)
	GetReviewComment(ctx context.Context, pullRequestID, commentID string) (ReviewComment, error)
	EditReviewComment(context.Context, StoreEditReviewComment) (ReviewComment, error)
	DeleteReviewComment(context.Context, StoreDeleteReviewComment) error
	HasReviewThreadParticipant(ctx context.Context, pullRequestID, threadID, userID string) (bool, error)
	SetReviewThreadResolution(context.Context, StoreSetReviewThreadResolution) error
}

type CreateReviewThreadInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	Anchor       ReviewAnchor
	Body         string
	// DiffVersionID identifies the diff the reviewer saw, including base-only changes.
	DiffVersionID string
}

func (s *LifecycleService) CreateReviewThread(ctx context.Context, input CreateReviewThreadInput) (ReviewThread, error) {
	store, pr, _, err := s.reviewThreadAccess(ctx, input.Actor, input.RepositoryID, input.Number, true)
	if err != nil {
		return ReviewThread{}, err
	}
	if !input.Anchor.valid() {
		return ReviewThread{}, ErrInvalidReviewAnchor
	}
	if input.Anchor.HeadOID != pr.ResolvedHeadOID || (input.DiffVersionID != "" && input.DiffVersionID != pr.DiffVersionID) {
		return ReviewThread{}, ErrConflict
	}
	if !validReviewComment(input.Body) {
		return ReviewThread{}, ErrInvalidReviewComment
	}
	anchorFingerprint := ""
	if s.comparison != nil {
		// A live comparison can supply evidence only if it still describes the
		// recorded snapshot. An anchor without evidence becomes outdated when
		// the snapshot changes.
		if comparison, compareErr := s.comparison.Compare(ctx, CompareInput{
			Actor: input.Actor, BaseRepositoryID: pr.RepositoryID, HeadRepositoryID: pr.HeadRepositoryID,
			BaseRef: pr.BaseRef, HeadRef: pr.HeadRef, PullRequestID: pr.ID,
		}); compareErr == nil && comparison.BaseOID == pr.ResolvedBaseOID && comparison.HeadOID == pr.ResolvedHeadOID {
			anchorFingerprint = comparisonAnchorFingerprint(comparison, input.Anchor)
		}
	}
	threadID := newPullRequestIdentifier()
	return store.CreateReviewThread(ctx, StoreCreateReviewThread{
		ThreadID: threadID, PullRequestID: pr.ID, ExpectedVersion: pr.Version, Anchor: input.Anchor,
		DiffVersionID: pr.DiffVersionID, AnchorFingerprint: anchorFingerprint,
		Comment: ReviewComment{ID: newPullRequestIdentifier(), ThreadID: threadID, AuthorID: input.Actor.UserID, Body: input.Body},
	})
}

type ListReviewThreadsInput struct {
	Actor          repository.Principal
	RepositoryID   string
	Number         int64
	UnresolvedOnly bool
}

func (s *LifecycleService) ListReviewThreads(ctx context.Context, input ListReviewThreadsInput) ([]ReviewThread, error) {
	store, pr, _, err := s.reviewThreadAccess(ctx, input.Actor, input.RepositoryID, input.Number, false)
	if err != nil {
		return nil, err
	}
	threads, err := store.ListReviewThreads(ctx, pr.ID, input.UnresolvedOnly)
	if err != nil {
		return nil, err
	}
	// Storage owns the atomic freshness update. Mirroring the parent context
	// into each comment keeps service results useful to transports that render a
	// comment without its enclosing thread.
	for index := range threads {
		for comment := range threads[index].Comments {
			threads[index].Comments[comment].DiffVersionID = threads[index].DiffVersionID
			threads[index].Comments[comment].DiffVersion = threads[index].DiffVersion
			threads[index].Comments[comment].Outdated = threads[index].Outdated
		}
	}
	return threads, nil
}

type ReplyToReviewThreadInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	ThreadID     string
	Body         string
}

// ReplyToReviewThread adds a comment at the thread's original anchor, even
// after the pull-request head moves or the thread is resolved.
func (s *LifecycleService) ReplyToReviewThread(ctx context.Context, input ReplyToReviewThreadInput) (ReviewComment, error) {
	store, pr, _, err := s.reviewThreadAccess(ctx, input.Actor, input.RepositoryID, input.Number, true)
	if err != nil {
		return ReviewComment{}, err
	}
	threadID, err := uuid.Parse(input.ThreadID)
	if err != nil {
		return ReviewComment{}, ErrNotFound
	}
	if !validReviewComment(input.Body) {
		return ReviewComment{}, ErrInvalidReviewComment
	}
	return store.CreateReviewReply(ctx, pr.ID, ReviewComment{
		ID: newPullRequestIdentifier(), ThreadID: threadID.String(), AuthorID: input.Actor.UserID, Body: input.Body,
	})
}

type EditReviewCommentInput struct {
	Actor           repository.Principal
	RepositoryID    string
	Number          int64
	CommentID       string
	Body            string
	ExpectedVersion int
}

func (s *LifecycleService) EditReviewComment(ctx context.Context, input EditReviewCommentInput) (ReviewComment, error) {
	store, pr, comment, err := s.authorizeReviewCommentChange(ctx, input.Actor, input.RepositoryID, input.Number, input.CommentID)
	if err != nil {
		return ReviewComment{}, err
	}
	if input.ExpectedVersion != comment.Version {
		return ReviewComment{}, ErrConflict
	}
	if !validReviewComment(input.Body) {
		return ReviewComment{}, ErrInvalidReviewComment
	}
	if input.Body == comment.Body {
		return ReviewComment{}, ErrNoChange
	}
	return store.EditReviewComment(ctx, StoreEditReviewComment{
		PullRequestID: pr.ID, CommentID: comment.ID, Body: input.Body, ExpectedVersion: input.ExpectedVersion,
	})
}

type DeleteReviewCommentInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	CommentID    string
	Request      audit.RequestContext
}

func (s *LifecycleService) DeleteReviewComment(ctx context.Context, input DeleteReviewCommentInput) error {
	store, pr, comment, err := s.authorizeReviewCommentChange(ctx, input.Actor, input.RepositoryID, input.Number, input.CommentID)
	if err != nil {
		return err
	}
	event := s.event(input.Actor, audit.ActionCommentDeleted, input.Request, pr.ID)
	event.SubjectType, event.SubjectID = audit.SubjectComment, comment.ID
	event.Detail = map[string]any{"repository_id": pr.RepositoryID, "number": pr.Number, "thread_id": comment.ThreadID}
	return store.DeleteReviewComment(ctx, StoreDeleteReviewComment{
		PullRequestID: pr.ID, CommentID: comment.ID, ActorID: input.Actor.UserID, Event: event,
	})
}

type SetReviewThreadResolutionInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	ThreadID     string
	Request      audit.RequestContext
}

func (s *LifecycleService) ResolveReviewThread(ctx context.Context, input SetReviewThreadResolutionInput) error {
	return s.setReviewThreadResolution(ctx, input, true)
}

func (s *LifecycleService) UnresolveReviewThread(ctx context.Context, input SetReviewThreadResolutionInput) error {
	return s.setReviewThreadResolution(ctx, input, false)
}

// A signed-in reader may resolve or unresolve a thread if they have repository
// write access or authored a comment in this thread. A soft-deleted comment
// still counts as participation.
func (s *LifecycleService) setReviewThreadResolution(ctx context.Context, input SetReviewThreadResolutionInput, resolved bool) error {
	store, pr, level, err := s.reviewThreadAccess(ctx, input.Actor, input.RepositoryID, input.Number, true)
	if err != nil {
		return err
	}
	threadID, err := uuid.Parse(input.ThreadID)
	if err != nil {
		return ErrNotFound
	}
	if !level.Allows(repository.LevelWrite) {
		participated, err := store.HasReviewThreadParticipant(ctx, pr.ID, threadID.String(), input.Actor.UserID)
		if err != nil {
			return err
		}
		if !participated {
			return ErrForbidden
		}
	}
	action := actionThreadResolved
	if !resolved {
		action = actionThreadUnresolved
	}
	event := s.event(input.Actor, action, input.Request, pr.ID)
	event.SubjectType, event.SubjectID = "review_thread", threadID.String()
	event.Detail = map[string]any{
		"repository_id": pr.RepositoryID, "number": pr.Number,
		"base_oid": pr.ResolvedBaseOID, "head_oid": pr.ResolvedHeadOID,
	}
	return store.SetReviewThreadResolution(ctx, StoreSetReviewThreadResolution{
		PullRequestID: pr.ID, ThreadID: threadID.String(), ActorID: input.Actor.UserID,
		Resolved: resolved, Event: event,
	})
}

func (s *LifecycleService) reviewThreadAccess(ctx context.Context, actor repository.Principal, repositoryID string, number int64, write bool) (ReviewThreadStore, PullRequest, repository.Level, error) {
	_, level, err := s.require(ctx, actor, repositoryID, repository.LevelRead)
	if err != nil {
		return nil, PullRequest{}, repository.LevelNone, err
	}
	if write && actor.IsAnonymous() {
		return nil, PullRequest{}, level, ErrAnonymousReviewComment
	}
	store, ok := s.store.(ReviewThreadStore)
	if !ok {
		return nil, PullRequest{}, level, errReviewThreadStore
	}
	pr, err := s.store.Get(ctx, repositoryID, number)
	return store, pr, level, err
}

func (s *LifecycleService) authorizeReviewCommentChange(ctx context.Context, actor repository.Principal, repositoryID string, number int64, commentID string) (ReviewThreadStore, PullRequest, ReviewComment, error) {
	store, pr, level, err := s.reviewThreadAccess(ctx, actor, repositoryID, number, true)
	if err != nil {
		return nil, PullRequest{}, ReviewComment{}, err
	}
	id, err := uuid.Parse(commentID)
	if err != nil {
		return nil, PullRequest{}, ReviewComment{}, ErrNotFound
	}
	comment, err := store.GetReviewComment(ctx, pr.ID, id.String())
	if err != nil {
		return nil, PullRequest{}, ReviewComment{}, err
	}
	// As with issue comments, the author or a repository writer may edit or delete.
	if comment.AuthorID != actor.UserID && !level.Allows(repository.LevelWrite) {
		return nil, PullRequest{}, ReviewComment{}, ErrForbidden
	}
	if comment.DeletedAt != nil {
		return nil, PullRequest{}, ReviewComment{}, ErrReviewCommentDeleted
	}
	return store, pr, comment, nil
}

func (a ReviewAnchor) valid() bool {
	return a.HeadOID != "" && (a.Side == DiffSideLeft || a.Side == DiffSideRight) &&
		a.Line > 0 && a.Line <= math.MaxInt32 && a.StartLine >= 0 && a.StartLine <= a.Line &&
		validReviewAnchorPath(a.FilePath)
}

func validReviewAnchorPath(name string) bool {
	return len(name) <= 4096 && utf8.ValidString(name) && strings.IndexByte(name, 0) < 0 &&
		!path.IsAbs(name) && path.Clean(name) == name && name != "." && name != ".." && !strings.HasPrefix(name, "../")
}

func validReviewComment(body string) bool {
	return utf8.ValidString(body) && strings.IndexByte(body, 0) < 0 && utf8.RuneCountInString(body) <= MaxBodyLength &&
		strings.TrimSpace(body) != ""
}
