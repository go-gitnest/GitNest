package pullrequest

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/repository"
)

var (
	errMergeAutomationStore  = errors.New("pull-request merge automation store is not configured")
	errScheduledMergeChanged = errors.New("the scheduled merge request changed")
)

// ScheduleMergeInput describes the merge to perform under the requesting
// account's current permissions when the worker picks it up. The account
// must hold write access to the base repository (and read access to a fork
// head) both when scheduling and when the merge is published; a revoked
// grant cancels the pending action.
type ScheduleMergeInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	Method       MergeMethod
	// ExpectedHeadOID, when set, pins the scheduling decision to the head
	// the caller reviewed, on the same terms as MergeInput. The pending
	// action itself still evaluates the pull request's head when the
	// worker reaches it.
	ExpectedHeadOID string
	Request         audit.RequestContext
}

// DisableAutoMergeInput cancels a pull request's auto-merge intent.
type DisableAutoMergeInput struct {
	Actor        repository.Principal
	RepositoryID string
	Number       int64
	Request      audit.RequestContext
}

// scheduledMergeKey identifies the exact request that authorized a journaled
// merge. Re-enabling auto-merge creates a new key, so an attempt journaled
// under the old key can no longer publish.
type scheduledMergeKey struct {
	ID    string `json:"id"`
	Queue bool   `json:"queue,omitempty"`
}

// scheduledMerge is one durable pending action: an auto-merge intent or a
// merge-queue entry, with everything the worker needs after a restart.
type scheduledMerge struct {
	key           scheduledMergeKey
	pullRequestID string
	repositoryID  string
	storageID     string
	number        int64
	actor         repository.Principal
	username      string
	email         string
	method        MergeMethod
	// Queue entries are pinned to the target tip they were validated
	// against; auto-merge intents leave these empty and evaluate against
	// the pull request's current comparison instead.
	baseRef  string
	baseOID  string
	disabled bool
}

// Finish reasons recorded in the audit detail when a pending action ends.
// They are stable identifiers, not prose; the requirements reason carries
// the evaluator's explanation after the colon.
const (
	finishMerged               = "merged"
	finishDisabled             = "disabled"
	finishStaleBase            = "stale_base"
	finishHeadMoved            = "head_moved"
	finishRequirementsUnmet    = "requirements_unmet"
	finishMergeConflict        = "merge_conflict"
	finishAccessRevoked        = "access_revoked"
	finishMethodDisabled       = "method_disabled"
	finishPullRequestClosed    = "pull_request_closed"
	finishPullRequestDraft     = "pull_request_draft"
	finishPullRequestMissing   = "pull_request_missing"
	finishRequesterUnavailable = "requester_unavailable"
	finishNoCommits            = "no_commits_to_merge"
)

type mergeAutomationStore interface {
	// addScheduledMerge persists the intent or entry and its audit event in
	// one transaction, returning the stored action. Re-queueing a pull
	// request that is already queued returns the existing entry unchanged,
	// keeping its place; re-enabling auto-merge replaces the intent.
	addScheduledMerge(context.Context, PullRequest, scheduledMergeKey, MergeMethod, string, audit.Event) (scheduledMerge, error)
	// disableAutoMerge marks the intent disabled and records the event if
	// there was an enabled intent to cancel.
	disableAutoMerge(context.Context, string, int64, audit.Event) error
	// listScheduledMerges returns every pending action: queue entries first,
	// grouped by repository in insertion order, then auto-merge intents
	// (including disabled ones awaiting cleanup) in creation order.
	listScheduledMerges(context.Context) ([]scheduledMerge, error)
	// finishScheduledMerge deletes the action if it is still the same one
	// and records the outcome. A replaced or already-finished action is a
	// no-op, which is what makes worker restarts and duplicate passes safe.
	finishScheduledMerge(context.Context, scheduledMerge, string) error
}

// EnableAutoMerge records the intent and evaluates it immediately: a pull
// request that already satisfies every requirement merges without further
// user action. Otherwise the intent stays pending and the worker retries it
// after head, check, or review updates (see MergeAutomationWorker).
func (s *MergeService) EnableAutoMerge(ctx context.Context, input ScheduleMergeInput) error {
	entry, err := s.scheduleMerge(ctx, input, false)
	if err != nil {
		return err
	}
	return s.processScheduledMerge(ctx, entry)
}

// DisableAutoMerge cancels the intent, including one the worker has already
// read whose ref update has yet to run: publication re-checks the intent
// inside its transaction. Disabling when no intent exists is a no-op.
func (s *MergeService) DisableAutoMerge(ctx context.Context, input DisableAutoMergeInput) error {
	base, err := requireMergeWrite(ctx, s.access, input.Actor, input.RepositoryID)
	if err != nil {
		return err
	}
	pr, err := s.store.Get(ctx, base.ID, input.Number)
	if err != nil {
		return err
	}
	store, ok := s.store.(mergeAutomationStore)
	if !ok {
		return errMergeAutomationStore
	}
	actorID, kind, address, agent := audit.Actor(input.Actor.UserID, input.Actor.IsInstanceAdmin, input.Request)
	event := audit.Event{
		Action: audit.ActionAutoMergeDisabled, ActorID: actorID, ActorKind: kind,
		ScopeType: audit.ScopeRepository, ScopeID: pr.RepositoryID,
		SubjectType:   audit.SubjectAutoMerge,
		Detail:        map[string]any{"pull_request_id": pr.ID, "number": pr.Number, "reason": finishDisabled},
		SourceAddress: address, UserAgent: agent,
	}
	return store.disableAutoMerge(ctx, base.ID, input.Number, event)
}

// EnqueueMerge adds a pull request to its repository's merge queue and
// returns the entry ID. The entry is pinned to the target branch tip it was
// validated against. Repeating the request for a pending entry keeps its
// original place and returns the same ID. The worker merges entries in
// insertion order; enqueueing does not merge inline, so a new entry can
// never jump ahead of one already waiting.
func (s *MergeService) EnqueueMerge(ctx context.Context, input ScheduleMergeInput) (string, error) {
	entry, err := s.scheduleMerge(ctx, input, true)
	if err != nil {
		return "", err
	}
	return entry.key.ID, nil
}

func (s *MergeService) scheduleMerge(ctx context.Context, input ScheduleMergeInput, queue bool) (scheduledMerge, error) {
	base, err := requireMergeWrite(ctx, s.access, input.Actor, input.RepositoryID)
	if err != nil {
		return scheduledMerge{}, err
	}
	pr, err := s.store.Get(ctx, base.ID, input.Number)
	if err != nil {
		return scheduledMerge{}, err
	}
	if err := pr.Mergeable(); err != nil {
		return scheduledMerge{}, err
	}
	if input.ExpectedHeadOID != "" && input.ExpectedHeadOID != pr.ResolvedHeadOID {
		return scheduledMerge{}, ErrHeadRefMoved
	}
	if _, err := requireMergeHeadRead(ctx, s.access, input.Actor, base, pr.HeadRepositoryID); err != nil {
		return scheduledMerge{}, err
	}
	methods, err := s.store.GetAllowedMergeMethods(ctx, base.ID)
	if err != nil {
		return scheduledMerge{}, err
	}
	method, err := methods.selectMethod(input.Method)
	if err != nil {
		return scheduledMerge{}, err
	}
	store, ok := s.store.(mergeAutomationStore)
	if !ok {
		return scheduledMerge{}, errMergeAutomationStore
	}
	key := scheduledMergeKey{ID: newPullRequestIdentifier(), Queue: queue}
	actorID, kind, address, agent := audit.Actor(input.Actor.UserID, input.Actor.IsInstanceAdmin, input.Request)
	event := scheduledMergeEvent(pr, key)
	event.ActorID, event.ActorKind = actorID, kind
	event.SourceAddress, event.UserAgent = address, agent
	return store.addScheduledMerge(ctx, pr, key, method, input.Actor.UserID, event)
}

func scheduledMergeEvent(pr PullRequest, key scheduledMergeKey) audit.Event {
	action, subject := audit.ActionAutoMergeEnabled, audit.SubjectAutoMerge
	if key.Queue {
		action, subject = audit.ActionMergeQueueEntryAdded, audit.SubjectMergeQueueEntry
	}
	return audit.Event{
		Action: action, ActorKind: audit.ActorSystem,
		ScopeType: audit.ScopeRepository, ScopeID: pr.RepositoryID,
		SubjectType: subject, SubjectID: key.ID,
		Detail: map[string]any{"pull_request_id": pr.ID, "number": pr.Number},
	}
}

// MergeAutomationWorker drains pending auto-merge intents and merge-queue
// entries. All state lives in the store, so stopping and restarting the
// worker neither loses nor duplicates an entry: finished actions are
// deleted, and a merge interrupted mid-publication is reconciled from its
// journal before any new attempt.
type MergeAutomationWorker struct {
	service *MergeService
}

func NewMergeAutomationWorker(service *MergeService) *MergeAutomationWorker {
	return &MergeAutomationWorker{service: service}
}

// ProcessOnce evaluates every pending action once, in queue order. A failed
// entry is removed with its reason recorded and never blocks later entries.
// Call it after head, check, or review updates, or drive it from Run.
// The returned error joins the transient failures that left entries pending
// for a later pass; terminal outcomes are recorded, not returned.
func (w *MergeAutomationWorker) ProcessOnce(ctx context.Context) error {
	store, ok := w.service.store.(mergeAutomationStore)
	if !ok {
		return errMergeAutomationStore
	}
	entries, err := store.listScheduledMerges(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		if err := w.service.processScheduledMerge(ctx, entry); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Run processes pending actions immediately and then on every interval
// until the context ends, mirroring the e-mail dispatcher's contract: a
// transient pass failure is returned for the supervisor to restart, and
// the durable entries make that restart safe.
func (w *MergeAutomationWorker) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	for {
		if err := w.ProcessOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// processScheduledMerge evaluates one pending action. It returns an error
// only when the action stays pending because of a transient failure;
// blocked auto-merge intents and terminal outcomes return nil.
func (s *MergeService) processScheduledMerge(ctx context.Context, entry scheduledMerge) error {
	store, ok := s.store.(mergeAutomationStore)
	if !ok {
		return errMergeAutomationStore
	}
	finish := func(reason string) error {
		return store.finishScheduledMerge(ctx, entry, reason)
	}
	if entry.disabled {
		// The disable already wrote its audit record; this is cleanup.
		return finish(finishDisabled)
	}
	if entry.actor.IsAnonymous() {
		return finish(finishRequesterUnavailable)
	}
	base, err := requireMergeWrite(ctx, s.access, entry.actor, entry.repositoryID)
	if err != nil {
		if errors.Is(err, ErrForbidden) || errors.Is(err, ErrNotFound) {
			return finish(finishAccessRevoked)
		}
		return err
	}
	pr, err := s.store.Get(ctx, base.ID, entry.number)
	if errors.Is(err, ErrNotFound) {
		return finish(finishPullRequestMissing)
	}
	if err != nil {
		return err
	}
	if pr.State == StateMerged {
		return finish(finishMerged)
	}
	if pr.mergePending {
		// A previous pass (possibly before a restart) journaled a merge
		// whose publication was interrupted. Reconcile it from the journal
		// instead of attempting a second merge.
		reconciled, err := s.ReconcileMerge(ctx, GetInput{
			Actor: entry.actor, RepositoryID: entry.repositoryID, Number: entry.number,
		})
		if err != nil {
			return err
		}
		if reconciled.State == StateMerged {
			return finish(finishMerged)
		}
		pr = reconciled
	}
	if err := pr.Mergeable(); err != nil {
		switch {
		case errors.Is(err, ErrDraftNotMergeable) && !entry.key.Queue:
			return nil // Ready-for-review makes the intent evaluable again.
		case errors.Is(err, ErrDraftNotMergeable):
			return finish(finishPullRequestDraft)
		case errors.Is(err, ErrAlreadyMerged):
			return finish(finishMerged)
		case errors.Is(err, ErrMergePending):
			return nil
		default:
			return finish(finishPullRequestClosed)
		}
	}
	if entry.key.Queue {
		if err := s.verifyQueueBase(ctx, base, pr, entry); err != nil {
			if errors.Is(err, ErrBaseRefMoved) {
				return finish(finishStaleBase)
			}
			return err
		}
	}
	snapshot, err := s.store.LoadMergeabilitySnapshot(ctx, base.ID, pr.Number)
	if err != nil {
		return err
	}
	if snapshot.Reviews.HeadOID != pr.ResolvedHeadOID {
		if entry.key.Queue {
			return finish(finishHeadMoved)
		}
		return nil
	}
	snapshot.BaseOID = pr.ResolvedBaseOID
	snapshot.Conflicts = snapshot.Conflicts.normalized(pr.ResolvedBaseOID, pr.ResolvedHeadOID)
	if evaluation := EvaluateMergeability(snapshot); !evaluation.Mergeable {
		if evaluation.ConflictState == ConflictUnknown &&
			len(evaluation.BlockedChecks) == 0 && evaluation.Reviews.Satisfied {
			// Only the conflict computation is outstanding. Wait for the
			// mergeability worker instead of finishing a queue entry for
			// a state that is not a refusal.
			return nil
		}
		if entry.key.Queue {
			if evaluation.Conflicting && len(evaluation.BlockedChecks) == 0 && evaluation.Reviews.Satisfied {
				return finish(finishMergeConflict)
			}
			return finish(finishRequirementsUnmet + ": " + requirementsDetail(evaluation))
		}
		return nil // Requirements may be met by a later check, review, or head update.
	}
	identity := scheduledIdentity(entry)
	_, err = s.merge(ctx, MergeInput{
		Actor: entry.actor, RepositoryID: entry.repositoryID, Number: entry.number,
		Method: entry.method, Author: identity, Committer: identity,
	}, &entry.key)
	switch {
	case err == nil, errors.Is(err, ErrAlreadyMerged):
		return finish(finishMerged)
	case errors.Is(err, errScheduledMergeChanged):
		// Disabled or replaced while publishing; the newer state owns the
		// outcome, and a disabled row is cleaned up on the next pass.
		return nil
	case errors.Is(err, ErrForbidden), errors.Is(err, ErrNotFound):
		return finish(finishAccessRevoked)
	case errors.Is(err, ErrMergeMethodDisabled), errors.Is(err, ErrUnsupportedMergeMethod):
		return finish(finishMethodDisabled)
	case errors.Is(err, ErrClosedNotMergeable):
		return finish(finishPullRequestClosed)
	case errors.Is(err, ErrDraftNotMergeable):
		if entry.key.Queue {
			return finish(finishPullRequestDraft)
		}
		return nil
	case errors.Is(err, ErrCheckRequirementsUnmet), errors.Is(err, ErrReviewRequirementUnmet):
		if entry.key.Queue {
			return finish(finishRequirementsUnmet + ": " + err.Error())
		}
		return nil
	case errors.Is(err, ErrMergeConflict):
		if entry.key.Queue {
			return finish(finishMergeConflict)
		}
		return nil // A head update may resolve the conflict.
	case errors.Is(err, ErrMergeabilityUnknown):
		return nil // The computation for the current pair is still pending.
	case errors.Is(err, ErrNoRebaseCommits), errors.Is(err, ErrIdenticalMergeTips):
		if entry.key.Queue {
			return finish(finishNoCommits)
		}
		return nil
	case errors.Is(err, ErrBaseRefMoved):
		if entry.key.Queue {
			return finish(finishStaleBase)
		}
		return nil // The refreshed comparison makes the intent evaluable.
	case errors.Is(err, ErrHeadRefMoved):
		if entry.key.Queue {
			return finish(finishHeadMoved)
		}
		return nil
	case errors.Is(err, ErrConflict):
		return nil // The pull request changed under us; retry next pass.
	default:
		// Includes ErrMergePending: the journal is retained and the next
		// pass reconciles it before attempting anything new.
		return err
	}
}

// verifyQueueBase pins the entry to the target tip it was validated
// against. Any movement of the target ref, or a retargeted pull request,
// makes the entry stale; it is removed rather than merged against a base
// nobody re-validated. The merge itself still compare-and-swaps the ref.
func (s *MergeService) verifyQueueBase(ctx context.Context, base repository.Repository, pr PullRequest, entry scheduledMerge) error {
	if pr.BaseRef != entry.baseRef || pr.ResolvedBaseOID != entry.baseOID {
		return ErrBaseRefMoved
	}
	branch, err := branchName(pr.BaseRef, "")
	if err != nil {
		return ErrBaseRefMoved
	}
	path, err := s.layout.RepositoryPath(base.StorageID)
	if err != nil {
		return err
	}
	return verifyMergeBranch(ctx, s.runner, path, branch, entry.baseOID, ErrBaseRefMoved)
}

func requirementsDetail(evaluation MergeabilityEvaluation) string {
	if evaluation.Conflicting {
		return "the pull request has merge conflicts"
	}
	if len(evaluation.BlockedChecks) != 0 {
		return (&UnsatisfiedCheckRequirementsError{Evaluation: evaluation}).Error()
	}
	reviews := evaluation.Reviews
	detail := fmt.Sprintf("review requirement is not satisfied: %d approvals missing", reviews.MissingApprovals)
	for _, reviewer := range reviews.MissingReviewers {
		detail += fmt.Sprintf(", approval from %s missing", reviewer.Username)
	}
	if len(reviews.ChangesRequestedBy) != 0 {
		detail += ", changes requested"
	}
	return detail
}

// scheduledIdentity is the recorded identity of the requesting account,
// resolved from the account row when the action was listed. The fallback
// keeps a merge attributable if the account record is incomplete.
func scheduledIdentity(entry scheduledMerge) platformgit.CommitIdentity {
	name := entry.username
	if name == "" {
		name = entry.actor.UserID
	}
	email := entry.email
	if email == "" {
		email = name + "@users.noreply.invalid"
	}
	return platformgit.CommitIdentity{Name: name, Email: email}
}
