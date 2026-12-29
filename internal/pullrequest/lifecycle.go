package pullrequest

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/references"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

// State is the lifecycle state of a pull request.
type State string

const (
	StateOpen   State = "open"
	StateClosed State = "closed"
	StateMerged State = "merged"
)

var (
	ErrForbidden          = errors.New("you may not change this pull request")
	ErrAnonymousAuthor    = errors.New("opening a pull request requires a signed-in account")
	ErrInvalidTitle       = errors.New("the pull-request title must be between 1 and 256 characters")
	ErrInvalidBody        = errors.New("the pull-request body must be at most 65536 characters")
	ErrIdenticalRefs      = errors.New("a pull request needs different base and head refs")
	ErrAlreadyInState     = errors.New("the pull request is already in that state")
	ErrAlreadyDraft       = errors.New("the pull request is already a draft")
	ErrAlreadyReady       = errors.New("the pull request is already ready for review")
	ErrDraftNotMergeable  = errors.New("a draft pull request cannot be merged")
	ErrClosedNotMergeable = errors.New("a closed pull request cannot be merged")
	ErrNoChange           = errors.New("the pull-request edit changes nothing")
	ErrConflict           = errors.New("the pull request changed since you read it")
	ErrInvalidState       = errors.New("the pull-request state filter must be open, closed, merged, or all")
)

const (
	MaxTitleLength  = 256
	MaxBodyLength   = 65536
	DefaultPageSize = 30
	MaxPageSize     = 100
)

// PullRequest is the durable lifecycle and comparison projection.
type PullRequest struct {
	ID               string
	RepositoryID     string
	Number           int64
	AuthorID         string
	Title            string
	Body             string
	BaseRepositoryID string
	BaseRef          string
	HeadRepositoryID string
	HeadRef          string
	ResolvedBaseOID  string
	ResolvedHeadOID  string
	MergeBaseOID     string
	// BaseOID, HeadOID, and MergeBase are compatibility aliases for callers
	// that use the comparison service's field names.
	BaseOID            string
	HeadOID            string
	MergeBase          string
	State              State
	Draft              bool
	ClosedAt           *time.Time
	ClosedBy           string
	MergeMethod        MergeMethod
	MergeCommitOID     string   // Final target tip for every merge method.
	ReplayedCommitOIDs []string // Oldest first, present for rebase merges.
	MergedAt           *time.Time
	MergedBy           string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	Version            int
	mergePending       bool
	// DiffVersionID points at the immutable comparison currently recorded for
	// this pull request. CurrentDiffVersion is loaded by the PostgreSQL store
	// and is empty for older in-memory callers that do not persist versions.
	DiffVersionID      string
	CurrentDiffVersion DiffVersion
	DiffVersion        DiffVersion
}

func (p PullRequest) IsOpen() bool { return p.State == StateOpen }

// CanMerge is the lifecycle portion of mergeability.
func (p PullRequest) CanMerge() bool { return p.Mergeable() == nil }

// Mergeable returns a named error for callers that need to explain the block.
func (p PullRequest) Mergeable() error {
	if p.State == StateMerged {
		return ErrAlreadyMerged
	}
	if p.State != StateOpen {
		return ErrClosedNotMergeable
	}
	if p.Draft {
		return ErrDraftNotMergeable
	}
	if p.mergePending {
		return ErrMergePending
	}
	return nil
}

// ComparisonService resolves and validates refs. The comparison service from
// comparison.go satisfies this interface.
type ComparisonService interface {
	Compare(context.Context, CompareInput) (Comparison, error)
}

// Store persists lifecycle changes. Implementations must write an Event in the
// same transaction as the mutation when Event is non-zero.
type LifecycleStore interface {
	Create(context.Context, StoreCreate) (PullRequest, error)
	Get(context.Context, string, int64) (PullRequest, error)
	List(context.Context, StoreList) (Page, error)
	Edit(context.Context, StoreEdit) (PullRequest, error)
	SetState(context.Context, StoreSetState) (PullRequest, error)
	SetDraft(context.Context, StoreSetDraft) (PullRequest, error)
}

// PullRequestStore is the lifecycle store contract. The comparison workstream
// already owns the package-level Store name, so this alias keeps the two APIs
// unambiguous while offering an application-oriented name.
type PullRequestStore = LifecycleStore

// StoreCreate is the fully resolved create request passed to storage.
type StoreCreate struct {
	ID           string
	RepositoryID string
	AuthorID     string
	Title        string
	Body         string
	Comparison   Comparison
	Draft        bool
	Event        audit.Event
	// LinkedIssues are the issues the body names, resolved by the
	// service. The store records them in the creating transaction and
	// drops a target that resolves to the pull request itself, whose
	// number only the store knows.
	LinkedIssues []LinkedTarget
}

// StoreEdit carries the complete new projection. Comparison is nil for a
// title/body-only edit and non-nil when the recorded base or head comparison
// changed. The store records the new immutable diff version, updates thread
// freshness and applies stale approval dismissal in the same transaction.
type StoreEdit struct {
	RepositoryID    string
	Number          int64
	ActorID         string
	ActorKind       audit.ActorKind
	Title           string
	Body            string
	ExpectedVersion int
	Comparison      *Comparison
	// SyncLinkedIssues replaces the body-derived linked-issue marks
	// with LinkedIssues in the edit transaction. It is set only when
	// the body changed: a comparison refresh carries the same body
	// through an actor who may not resolve every qualified reference
	// in it, and must not erase links it cannot see. Explicit links
	// are never touched by a body sync.
	SyncLinkedIssues bool
	LinkedIssues     []LinkedTarget
}

type StoreSetState struct {
	RepositoryID string
	Number       int64
	ActorID      string
	State        State
	Expect       State
	Event        audit.Event
}

type StoreSetDraft struct {
	RepositoryID string
	Number       int64
	Draft        bool
	Expect       bool
	Event        audit.Event
}

// StoreList is a keyset query. LabelID and MilestoneID are carried for the
// shared list contract. Their attachment tables currently only support issues,
// so the database store leaves those two filters unbound until PR attachments
// are introduced.
type StoreList struct {
	RepositoryID string
	State        State
	AuthorID     string
	LabelID      string
	MilestoneID  string
	BaseRef      string
	Limit        int
	Before       *Cursor
}

type Cursor struct {
	CreatedAt time.Time
	ID        string
}

type Page struct {
	PullRequests []PullRequest
	Next         *Cursor
	HasMore      bool
}

func SortKeyOf(pr PullRequest) Cursor { return Cursor{CreatedAt: pr.CreatedAt, ID: pr.ID} }

// Timeline actions for linked issues. A plain body mention is a
// reference; an explicit link or a closing keyword is a link. The issue
// timeline uses the same two spellings from the other side.
const (
	TimelineActionReferenced = "referenced"
	TimelineActionLinked     = "linked"
)

// TimelineEvent is a lifecycle event projected for a pull-request reader.
// Owner, Repository, and Number name the other end of a linked-issue or
// reference event and are empty for lifecycle events.
type TimelineEvent struct {
	ID        string
	Action    string
	ActorID   string
	ActorName string
	CreatedAt time.Time
	Owner     string
	// Repository is the linked issue's repository name.
	Repository string
	Number     int64
}

// TimelineRow carries the linked repository's identifier for the
// service's per-reader visibility check, mirroring issues.TimelineRow.
// It never reaches a reader.
type TimelineRow struct {
	TimelineEvent
	LinkedRepositoryID string
}

type TimelineStore interface {
	Timeline(context.Context, string) ([]TimelineRow, error)
}

// LifecycleService implements pull-request creation and lifecycle use cases.
type LifecycleService struct {
	access     AccessService
	store      LifecycleStore
	comparison ComparisonService
	refs       *references.Service
}

// PullRequestService names the lifecycle service in application wiring.
type PullRequestService = LifecycleService

func NewLifecycleService(access AccessService, store LifecycleStore, comparison ComparisonService) *LifecycleService {
	return &LifecycleService{access: access, store: store, comparison: comparison}
}

// NewPullRequestService is an explicit alias for callers constructing the
// lifecycle use cases beside the comparison service.
func NewPullRequestService(access AccessService, store LifecycleStore, comparison ComparisonService) *LifecycleService {
	return NewLifecycleService(access, store, comparison)
}

type CreateInput struct {
	Actor            repository.Principal
	RepositoryID     string
	BaseRepositoryID string
	HeadRepositoryID string
	BaseRef          string
	HeadRef          string
	BaseBranch       string
	HeadBranch       string
	Title            string
	Body             string
	Draft            bool
	Request          audit.RequestContext
}

func (s *LifecycleService) Create(ctx context.Context, input CreateInput) (PullRequest, error) {
	if input.Actor.IsAnonymous() {
		return PullRequest{}, ErrAnonymousAuthor
	}
	title := strings.TrimSpace(input.Title)
	if title == "" || len([]rune(title)) > MaxTitleLength {
		return PullRequest{}, ErrInvalidTitle
	}
	if len([]rune(input.Body)) > MaxBodyLength {
		return PullRequest{}, ErrInvalidBody
	}
	baseID := input.BaseRepositoryID
	if baseID == "" {
		baseID = input.RepositoryID
	}
	headID := input.HeadRepositoryID
	if headID == "" {
		headID = baseID
	}
	baseRef, err := branchName(input.BaseRef, input.BaseBranch)
	if err != nil {
		return PullRequest{}, err
	}
	headRef, err := branchName(input.HeadRef, input.HeadBranch)
	if err != nil {
		return PullRequest{}, err
	}
	if baseID == headID && baseRef == headRef {
		return PullRequest{}, ErrIdenticalRefs
	}
	if s.comparison == nil || s.store == nil {
		return PullRequest{}, errors.New("pull-request lifecycle service is not configured")
	}
	// The base repository is the target of the new discussion and must be
	// visible before any comparison work is attempted. The comparison service
	// separately authorizes the head repository, mapping an inaccessible fork
	// to the same not-found response as a missing ref.
	if _, _, err := s.require(ctx, input.Actor, baseID, repository.LevelRead); err != nil {
		return PullRequest{}, err
	}
	if headID != baseID {
		if _, _, err := s.require(ctx, input.Actor, headID, repository.LevelRead); err != nil {
			// A private or missing head repository is intentionally the same
			// not-found result as a missing ref.
			return PullRequest{}, ErrNotFound
		}
	}
	comparison, err := s.comparison.Compare(ctx, CompareInput{
		Actor: input.Actor, BaseRepositoryID: baseID, HeadRepositoryID: headID,
		BaseRef: baseRef, HeadRef: headRef,
	})
	if err != nil {
		return PullRequest{}, err
	}
	comparison.BaseRepositoryID = baseID
	comparison.HeadRepositoryID = headID
	comparison.BaseRef = baseRef
	comparison.HeadRef = headRef
	if comparison.MergeBaseOID == "" {
		comparison.MergeBaseOID = comparison.MergeBase
	}
	targets, err := s.bodyTargets(ctx, input.Actor, baseID, input.Body)
	if err != nil {
		return PullRequest{}, err
	}
	id := newPullRequestIdentifier()
	comparison.PullRequestID = id
	if comparison.PatchFingerprint == "" {
		comparison.PatchFingerprint = comparisonPatchFingerprint(comparison)
	}
	event := s.event(input.Actor, audit.ActionPullRequestOpened, input.Request, id)
	event.Detail = map[string]any{
		"number": 0, "title": title, "state": string(StateOpen), "draft": input.Draft,
		"repository_id": baseID,
	}
	return s.store.Create(ctx, StoreCreate{
		ID: id, RepositoryID: baseID, AuthorID: input.Actor.UserID,
		Title: title, Body: input.Body, Comparison: comparison, Draft: input.Draft, Event: event,
		LinkedIssues: targets,
	})
}

type GetInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
}

func (s *LifecycleService) Get(ctx context.Context, input GetInput) (PullRequest, error) {
	if _, _, err := s.require(ctx, input.Actor, input.RepositoryID, repository.LevelRead); err != nil {
		return PullRequest{}, err
	}
	return s.store.Get(ctx, input.RepositoryID, input.Number)
}

// DiffVersionStore reads immutable snapshots after service authorization.
type DiffVersionStore interface {
	ListDiffVersions(context.Context, string) ([]DiffVersion, error)
	GetDiffVersion(context.Context, string) (DiffVersion, error)
}

func (s *LifecycleService) ListDiffVersions(ctx context.Context, input GetInput) ([]DiffVersion, error) {
	pr, err := s.getForDiffHistory(ctx, input)
	if err != nil {
		return nil, err
	}
	store, ok := s.store.(DiffVersionStore)
	if !ok {
		return nil, errors.New("pull-request diff versions are not configured")
	}
	return store.ListDiffVersions(ctx, pr.ID)
}

type GetDiffVersionInput struct {
	GetInput
	VersionID string
}

func (s *LifecycleService) GetDiffVersion(ctx context.Context, input GetDiffVersionInput) (DiffVersion, error) {
	pr, err := s.getForDiffHistory(ctx, input.GetInput)
	if err != nil {
		return DiffVersion{}, err
	}
	store, ok := s.store.(DiffVersionStore)
	if !ok {
		return DiffVersion{}, errors.New("pull-request diff versions are not configured")
	}
	return diffVersionForPullRequest(ctx, store, pr.ID, input.VersionID)
}

func (s *LifecycleService) getForDiffHistory(ctx context.Context, input GetInput) (PullRequest, error) {
	pr, err := s.Get(ctx, input)
	if err != nil {
		return PullRequest{}, err
	}
	if pr.HeadRepositoryID != pr.RepositoryID {
		if _, _, err := s.require(ctx, input.Actor, pr.HeadRepositoryID, repository.LevelRead); err != nil {
			return PullRequest{}, err
		}
	}
	return pr, nil
}

func diffVersionForPullRequest(ctx context.Context, store DiffVersionStore, pullRequestID, versionID string) (DiffVersion, error) {
	id, err := uuid.Parse(versionID)
	if err != nil {
		return DiffVersion{}, ErrNotFound
	}
	version, err := store.GetDiffVersion(ctx, id.String())
	if err != nil {
		return DiffVersion{}, err
	}
	if version.PullRequestID != pullRequestID {
		return DiffVersion{}, ErrNotFound
	}
	return version, nil
}

// RefreshComparison re-resolves the existing refs and feeds a changed result
// through StoreEdit. This is the lifecycle hook for a push or force push. It
// deliberately uses the same optimistic version and transactional update path
// as a base-ref edit, keeping diff versions, thread freshness and dismissals
// consistent with the stored head.
type RefreshComparisonInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
}

func (s *LifecycleService) RefreshComparison(ctx context.Context, input RefreshComparisonInput) (PullRequest, error) {
	existing, _, err := s.authorizeChange(ctx, input.Actor, input.RepositoryID, input.Number)
	if err != nil {
		return PullRequest{}, err
	}
	if existing.State == StateMerged {
		return PullRequest{}, ErrAlreadyMerged
	}
	if s.comparison == nil {
		return PullRequest{}, errors.New("pull-request comparison service is not configured")
	}
	resolved, err := s.comparison.Compare(ctx, CompareInput{
		Actor: input.Actor, BaseRepositoryID: existing.RepositoryID, HeadRepositoryID: existing.HeadRepositoryID,
		BaseRef: existing.BaseRef, HeadRef: existing.HeadRef, PullRequestID: existing.ID,
	})
	if err != nil {
		return PullRequest{}, err
	}
	resolved.BaseRepositoryID = existing.RepositoryID
	resolved.HeadRepositoryID = existing.HeadRepositoryID
	resolved.BaseRef = existing.BaseRef
	resolved.HeadRef = existing.HeadRef
	if resolved.MergeBaseOID == "" {
		resolved.MergeBaseOID = resolved.MergeBase
	}
	if resolved.PatchFingerprint == "" {
		resolved.PatchFingerprint = comparisonPatchFingerprint(resolved)
	}
	if comparisonIsCurrent(existing, resolved) {
		return existing, nil
	}
	actorID, actorKind, _, _ := audit.Actor(input.Actor.UserID, input.Actor.IsInstanceAdmin, audit.RequestContext{})
	updated, err := s.store.Edit(ctx, StoreEdit{
		RepositoryID: input.RepositoryID, Number: input.Number, ActorID: actorID, ActorKind: actorKind,
		Title: existing.Title, Body: existing.Body, ExpectedVersion: existing.Version, Comparison: &resolved,
	})
	if errors.Is(err, ErrConflict) {
		// Another worker may already have committed this same comparison.
		latest, readErr := s.store.Get(ctx, input.RepositoryID, input.Number)
		if readErr == nil && comparisonIsCurrent(latest, resolved) {
			return latest, nil
		}
	}
	return updated, err
}

func comparisonIsCurrent(pr PullRequest, comparison Comparison) bool {
	return pr.ResolvedBaseOID == comparison.BaseOID && pr.ResolvedHeadOID == comparison.HeadOID &&
		pr.BaseRef == comparison.BaseRef && pr.HeadRepositoryID == comparison.HeadRepositoryID && pr.HeadRef == comparison.HeadRef &&
		pr.CurrentDiffVersion.PatchFingerprint == comparison.PatchFingerprint
}

// SynchronizeComparison is a descriptive alias for workers that process a
// repository push notification.
func (s *LifecycleService) SynchronizeComparison(ctx context.Context, input RefreshComparisonInput) (PullRequest, error) {
	return s.RefreshComparison(ctx, input)
}

type ListInput struct {
	Actor        repository.Principal
	RepositoryID string
	State        State
	AuthorID     string
	LabelID      string
	MilestoneID  string
	BaseRef      string
	Limit        int
	Before       *Cursor
}

func (s *LifecycleService) List(ctx context.Context, input ListInput) (Page, error) {
	if _, _, err := s.require(ctx, input.Actor, input.RepositoryID, repository.LevelRead); err != nil {
		return Page{}, err
	}
	switch strings.ToLower(strings.TrimSpace(string(input.State))) {
	case "", "all":
		input.State = ""
	case string(StateOpen):
		input.State = StateOpen
	case string(StateClosed):
		input.State = StateClosed
	case string(StateMerged):
		input.State = StateMerged
	default:
		return Page{}, ErrInvalidState
	}
	return s.store.List(ctx, StoreList{
		RepositoryID: input.RepositoryID, State: input.State, AuthorID: input.AuthorID,
		LabelID: input.LabelID, MilestoneID: input.MilestoneID, BaseRef: input.BaseRef,
		Limit: input.Limit, Before: input.Before,
	})
}

type EditInput struct {
	Actor           repository.Principal
	RepositoryID    string
	Number          int64
	Title           *string
	Body            *string
	BaseRef         *string
	BaseBranch      *string
	ExpectedVersion int
	Request         audit.RequestContext
}

func (s *LifecycleService) Edit(ctx context.Context, input EditInput) (PullRequest, error) {
	existing, _, err := s.authorizeChange(ctx, input.Actor, input.RepositoryID, input.Number)
	if err != nil {
		return PullRequest{}, err
	}
	title := existing.Title
	if input.Title != nil {
		title = strings.TrimSpace(*input.Title)
		if title == "" || len([]rune(title)) > MaxTitleLength {
			return PullRequest{}, ErrInvalidTitle
		}
	}
	body := existing.Body
	if input.Body != nil {
		body = *input.Body
		if len([]rune(body)) > MaxBodyLength {
			return PullRequest{}, ErrInvalidBody
		}
	}
	var comparison *Comparison
	if input.BaseRef != nil || input.BaseBranch != nil {
		requested := existing.BaseRef
		if input.BaseRef != nil {
			requested = *input.BaseRef
		} else if input.BaseBranch != nil {
			requested = *input.BaseBranch
		}
		baseRef, err := branchName(requested, "")
		if err != nil {
			return PullRequest{}, err
		}
		if baseRef != existing.BaseRef {
			if existing.State == StateMerged {
				return PullRequest{}, ErrAlreadyMerged
			}
			if s.comparison == nil {
				return PullRequest{}, errors.New("pull-request comparison service is not configured")
			}
			resolved, err := s.comparison.Compare(ctx, CompareInput{
				Actor: input.Actor, BaseRepositoryID: existing.RepositoryID,
				HeadRepositoryID: existing.HeadRepositoryID, BaseRef: baseRef, HeadRef: existing.HeadRef,
				PullRequestID: existing.ID,
			})
			if err != nil {
				return PullRequest{}, err
			}
			resolved.BaseRepositoryID = existing.RepositoryID
			resolved.HeadRepositoryID = existing.HeadRepositoryID
			resolved.BaseRef = baseRef
			resolved.HeadRef = existing.HeadRef
			if resolved.MergeBaseOID == "" {
				resolved.MergeBaseOID = resolved.MergeBase
			}
			if resolved.PatchFingerprint == "" {
				resolved.PatchFingerprint = comparisonPatchFingerprint(resolved)
			}
			comparison = &resolved
		}
	}
	if title == existing.Title && body == existing.Body && comparison == nil {
		return PullRequest{}, ErrNoChange
	}
	expected := input.ExpectedVersion
	if expected < 1 {
		expected = existing.Version
	}
	// A merged pull request's closing was applied exactly once, at
	// merge time. Editing its body afterwards must not record new
	// closing intent that can never be applied, so the body-derived
	// marks freeze at the merge.
	syncLinked := body != existing.Body && existing.State != StateMerged
	var targets []LinkedTarget
	if syncLinked {
		var err error
		targets, err = s.bodyTargets(ctx, input.Actor, input.RepositoryID, body)
		if err != nil {
			return PullRequest{}, err
		}
	}
	actorID, actorKind, _, _ := audit.Actor(input.Actor.UserID, input.Actor.IsInstanceAdmin, input.Request)
	return s.store.Edit(ctx, StoreEdit{
		RepositoryID: input.RepositoryID, Number: input.Number, ActorID: actorID, ActorKind: actorKind,
		Title: title, Body: body, ExpectedVersion: expected, Comparison: comparison,
		SyncLinkedIssues: syncLinked, LinkedIssues: targets,
	})
}

type SetDraftInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	Request      audit.RequestContext
}

func (s *LifecycleService) ReadyForReview(ctx context.Context, input SetDraftInput) (PullRequest, error) {
	return s.setDraft(ctx, input, false)
}

func (s *LifecycleService) ConvertToDraft(ctx context.Context, input SetDraftInput) (PullRequest, error) {
	return s.setDraft(ctx, input, true)
}

func (s *LifecycleService) setDraft(ctx context.Context, input SetDraftInput, draft bool) (PullRequest, error) {
	pr, _, err := s.authorizeChange(ctx, input.Actor, input.RepositoryID, input.Number)
	if err != nil {
		return PullRequest{}, err
	}
	if pr.State == StateMerged {
		return PullRequest{}, ErrAlreadyMerged
	}
	if pr.Draft == draft {
		if draft {
			return PullRequest{}, ErrAlreadyDraft
		}
		return PullRequest{}, ErrAlreadyReady
	}
	action := audit.ActionPullRequestReadyForReview
	if draft {
		action = audit.ActionPullRequestConvertedDraft
	}
	event := s.event(input.Actor, action, input.Request, pr.ID)
	event.Detail = map[string]any{"draft": draft, "repository_id": input.RepositoryID, "number": pr.Number}
	return s.store.SetDraft(ctx, StoreSetDraft{
		RepositoryID: input.RepositoryID, Number: input.Number, Draft: draft, Expect: pr.Draft, Event: event,
	})
}

type CloseInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	Request      audit.RequestContext
}

func (s *LifecycleService) Close(ctx context.Context, input CloseInput) (PullRequest, error) {
	return s.transition(ctx, input.Actor, input.RepositoryID, input.Number, StateOpen, StateClosed, audit.ActionPullRequestClosed, input.Request)
}

type ReopenInput = CloseInput

func (s *LifecycleService) Reopen(ctx context.Context, input ReopenInput) (PullRequest, error) {
	return s.transition(ctx, input.Actor, input.RepositoryID, input.Number, StateClosed, StateOpen, audit.ActionPullRequestReopened, input.Request)
}

func (s *LifecycleService) transition(ctx context.Context, actor repository.Principal, repoID string, number int64, from, to State, action string, request audit.RequestContext) (PullRequest, error) {
	pr, _, err := s.authorizeChange(ctx, actor, repoID, number)
	if err != nil {
		return PullRequest{}, err
	}
	if pr.State != from {
		return PullRequest{}, ErrAlreadyInState
	}
	event := s.event(actor, action, request, pr.ID)
	event.Detail = map[string]any{
		"state": audit.Change{From: string(from), To: string(to)}, "repository_id": repoID, "number": number,
	}
	return s.store.SetState(ctx, StoreSetState{
		RepositoryID: repoID, Number: number, ActorID: actor.UserID, State: to, Expect: from, Event: event,
	})
}

// CheckMergeable reports the lifecycle portion of mergeability.
func (s *LifecycleService) CheckMergeable(ctx context.Context, input GetInput) error {
	pr, err := s.Get(ctx, input)
	if err != nil {
		return err
	}
	return pr.Mergeable()
}

func (s *LifecycleService) Timeline(ctx context.Context, input GetInput) ([]TimelineEvent, error) {
	if _, _, err := s.require(ctx, input.Actor, input.RepositoryID, repository.LevelRead); err != nil {
		return nil, err
	}
	store, ok := s.store.(TimelineStore)
	if !ok {
		return nil, errors.New("pull-request timeline is not configured")
	}
	pr, err := s.store.Get(ctx, input.RepositoryID, input.Number)
	if err != nil {
		return nil, err
	}
	rows, err := store.Timeline(ctx, pr.ID)
	if err != nil {
		return nil, err
	}
	// A linked issue in a repository this reader cannot read is omitted
	// from the timeline entirely, the same invisibility its reference
	// gets in the rendered body.
	visible := map[string]bool{pr.RepositoryID: true}
	events := make([]TimelineEvent, 0, len(rows))
	for _, row := range rows {
		if id := row.LinkedRepositoryID; id != "" {
			allowed, checked := visible[id]
			if !checked {
				_, _, err := s.require(ctx, input.Actor, id, repository.LevelRead)
				if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForbidden) {
					return nil, err
				}
				allowed = err == nil
				visible[id] = allowed
			}
			if !allowed {
				continue
			}
		}
		events = append(events, row.TimelineEvent)
	}
	return events, nil
}

func (s *LifecycleService) authorizeChange(ctx context.Context, actor repository.Principal, repoID string, number int64) (PullRequest, repository.Level, error) {
	_, level, err := s.require(ctx, actor, repoID, repository.LevelRead)
	if err != nil {
		return PullRequest{}, repository.LevelNone, err
	}
	pr, err := s.store.Get(ctx, repoID, number)
	if err != nil {
		return PullRequest{}, level, err
	}
	if level.Allows(repository.LevelWrite) || (actor.UserID != "" && actor.UserID == pr.AuthorID) {
		if pr.mergePending {
			return PullRequest{}, level, ErrMergePending
		}
		return pr, level, nil
	}
	return PullRequest{}, level, ErrForbidden
}

func (s *LifecycleService) require(ctx context.Context, actor repository.Principal, repoID string, level repository.Level) (repository.Repository, repository.Level, error) {
	return requireRepository(ctx, s.access, actor, repoID, level)
}

func requireRepository(ctx context.Context, access AccessService, actor repository.Principal, repoID string, level repository.Level) (repository.Repository, repository.Level, error) {
	if access == nil {
		return repository.Repository{}, repository.LevelNone, ErrNotFound
	}
	found, resolved, err := access.Require(ctx, actor, repoID, level)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return repository.Repository{}, repository.LevelNone, ErrNotFound
		}
		if errors.Is(err, repository.ErrForbidden) {
			return repository.Repository{}, repository.LevelNone, ErrForbidden
		}
		return repository.Repository{}, repository.LevelNone, err
	}
	return found, resolved, nil
}

func (s *LifecycleService) event(actor repository.Principal, action string, request audit.RequestContext, id string) audit.Event {
	kind := audit.ActorUser
	if actor.IsInstanceAdmin {
		kind = audit.ActorAdmin
	}
	return audit.Event{
		Action: action, ActorID: actor.UserID, ActorKind: kind,
		ScopeType: audit.ScopePullRequest, ScopeID: id,
		SubjectType: audit.SubjectPullRequest, SubjectID: id,
		SourceAddress: request.SourceAddress, UserAgent: request.UserAgent,
	}
}

func newPullRequestIdentifier() string {
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}
