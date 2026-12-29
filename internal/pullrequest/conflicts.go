package pullrequest

import (
	"context"
	"errors"
	"strings"
	"time"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
)

// ErrMergeabilityUnknown refuses a merge while the conflict computation for
// the current base/head pair has not finished. It is distinct from
// ErrMergeConflict: retrying after the worker runs may succeed, and no
// resolution guidance applies yet.
var ErrMergeabilityUnknown = errors.New("pull-request mergeability is still being computed")

var errMergeabilityStore = errors.New("pull-request mergeability store is not configured")

// maxStoredConflictingPaths bounds the persisted path list. The merge-tree
// output is already byte-bounded; this keeps one pathological merge from
// storing an unbounded list. The full count is not retained, only the
// truncation flag.
const maxStoredConflictingPaths = 512

// ConflictGuidance is the structured help path for resolving a conflict
// locally. Commands are complete shell lines a reader can copy; a transport
// renders them verbatim and does not re-derive branch names. The clone URL
// is the one value only the transport knows, so the fork form names it as
// the placeholder <base-repository-clone-url>.
type ConflictGuidance struct {
	BaseRef string
	HeadRef string
	// SameRepository reports whether the head branch lives in the base
	// repository; a fork head needs the base added as a second remote.
	SameRepository bool
	Commands       []string
}

// conflictGuidance builds the local resolution commands for a pull request.
// Branch names are validated branch refs, but they may still contain shell
// metacharacters such as a quote, so anything outside a conservative set is
// single-quoted.
func conflictGuidance(pr PullRequest) ConflictGuidance {
	baseRef, _ := branchName(pr.BaseRef, "")
	headRef, _ := branchName(pr.HeadRef, "")
	guidance := ConflictGuidance{
		BaseRef: baseRef, HeadRef: headRef,
		SameRepository: pr.HeadRepositoryID == "" || pr.HeadRepositoryID == pr.RepositoryID,
	}
	base, head := shellQuote(baseRef), shellQuote(headRef)
	if guidance.SameRepository {
		guidance.Commands = []string{
			"git fetch origin",
			"git checkout " + head,
			"git merge origin/" + base,
			"# Resolve the conflicts, then:",
			"git add --all",
			"git commit",
			"git push origin " + head,
		}
	} else {
		guidance.Commands = []string{
			"git remote add upstream <base-repository-clone-url>",
			"git fetch upstream",
			"git checkout " + head,
			"git merge upstream/" + base,
			"# Resolve the conflicts, then:",
			"git add --all",
			"git commit",
			"git push origin " + head,
		}
	}
	return guidance
}

func shellQuote(value string) string {
	if value != "" && !strings.ContainsFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '.' || r == '_' || r == '-' || r == '/')
	}) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// ConflictStatusStore reads the durable conflict status for one pull
// request. A pull request with no computation yet reports unknown.
type ConflictStatusStore interface {
	GetMergeability(context.Context, string) (ConflictStatus, error)
}

// GetConflictStatus reports the conflict state for the pull request's
// current base/head pair, with resolution guidance when it conflicts. The
// conflicting paths describe head content, so a fork head requires read
// access to the head repository as well; without it the result is the same
// not-found as an unreadable base repository. There is no anonymous or
// write path here: computation is the worker's job, never the reader's, so
// a pending computation reports unknown instead of computing inline.
func (s *LifecycleService) GetConflictStatus(ctx context.Context, input GetInput) (ConflictStatus, error) {
	pr, err := s.getForDiffHistory(ctx, input)
	if err != nil {
		return ConflictStatus{}, err
	}
	store, ok := s.store.(ConflictStatusStore)
	if !ok {
		return ConflictStatus{}, errMergeabilityStore
	}
	status, err := store.GetMergeability(ctx, pr.ID)
	if err != nil {
		return ConflictStatus{}, err
	}
	status = status.normalized(pr.ResolvedBaseOID, pr.ResolvedHeadOID)
	if status.State == ConflictConflicting {
		status.Guidance = conflictGuidance(pr)
	}
	return status, nil
}

// pendingMergeability is one durable computation job: an open pull request
// whose stored status is missing, unknown, or computed for a stale pair.
// The object IDs are the pull request's current comparison, which is what
// the computation must pin its result to.
type pendingMergeability struct {
	pullRequestID string
	repositoryID  string
	baseStorageID string
	headStorageID string
	number        int64
	baseOID       string
	headOID       string
}

type mergeabilityStore interface {
	// listPendingMergeability returns the oldest pending jobs, bounded.
	listPendingMergeability(context.Context, int) ([]pendingMergeability, error)
	// claimMergeability durably records the job as unknown for exactly
	// this pair before computing, unless the pull request has already
	// moved to a different pair. It reports whether the pair is still
	// current and the computation should proceed.
	claimMergeability(context.Context, pendingMergeability) (bool, error)
	// recordMergeability stores a computed result only if the durable row
	// still names the same pair, so a result for a superseded pair can
	// never overwrite the newer job. A superseded result is a no-op.
	recordMergeability(context.Context, pendingMergeability, ConflictStatus) error
}

// MergeabilityWorker drains durable conflict-detection jobs. All state lives
// in the store — a job is the pull request's mergeability row in the unknown
// state for its current pair, enqueued in the same transaction that records
// a create or a base/head update — so stopping and restarting the worker
// neither loses a job nor reports a stale result: an unfinished job simply
// stays unknown and is picked up again.
type MergeabilityWorker struct {
	service *MergeService
}

func NewMergeabilityWorker(service *MergeService) *MergeabilityWorker {
	return &MergeabilityWorker{service: service}
}

// mergeabilityBatch bounds one pass. Each computation is itself bounded by
// the Git runner; the batch keeps a backlog from turning one pass into an
// unbounded one, and Run simply takes the next batch.
const mergeabilityBatch = 100

// ProcessOnce computes the oldest pending batch once. A job whose
// computation fails stays unknown for a later pass and never blocks the
// rest of the batch. The returned error joins those transient failures;
// a superseded pair (the pull request moved while computing) is not an
// error, because the newer pair already has its own job.
func (w *MergeabilityWorker) ProcessOnce(ctx context.Context) error {
	store, ok := w.service.store.(mergeabilityStore)
	if !ok {
		return errMergeabilityStore
	}
	jobs, err := store.listPendingMergeability(ctx, mergeabilityBatch)
	if err != nil {
		return err
	}
	var failures []error
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		if err := w.service.computeMergeability(ctx, store, job); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Run computes pending jobs immediately and then on every interval until
// the context ends, mirroring the merge-automation worker's contract: a
// transient pass failure is returned for the supervisor to restart, and
// the durable jobs make that restart safe.
func (w *MergeabilityWorker) Run(ctx context.Context, interval time.Duration) error {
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

func (s *MergeService) computeMergeability(ctx context.Context, store mergeabilityStore, job pendingMergeability) error {
	current, err := store.claimMergeability(ctx, job)
	if err != nil || !current {
		return err
	}
	status := ConflictStatus{BaseOID: job.baseOID, HeadOID: job.headOID, ComputedAt: time.Now().UTC()}
	if job.baseOID == job.headOID {
		// Identical tips cannot conflict. The merge service refuses the
		// merge itself for having nothing to merge; that is a different
		// gate from conflicts.
		status.State = ConflictMergeable
		return store.recordMergeability(ctx, job, status)
	}
	basePath, err := s.layout.RepositoryPath(job.baseStorageID)
	if err != nil {
		return err
	}
	headPath, err := s.layout.RepositoryPath(job.headStorageID)
	if err != nil {
		return err
	}
	result, err := s.runner.CheckMergeTree(ctx, platformgit.MergeTreeRequest{
		RepositoryPath: basePath, HeadRepositoryPath: headPath,
		BaseOID: job.baseOID, HeadOID: job.headOID,
	})
	if err != nil {
		// The job stays unknown; a later pass retries. Nothing is
		// recorded, so a failed computation can never read as mergeable.
		return err
	}
	if !result.Conflicting {
		status.State = ConflictMergeable
		return store.recordMergeability(ctx, job, status)
	}
	status.State = ConflictConflicting
	status.ConflictingPaths = result.ConflictingPaths
	if len(status.ConflictingPaths) > maxStoredConflictingPaths {
		status.ConflictingPaths = status.ConflictingPaths[:maxStoredConflictingPaths]
		status.ConflictingPathsTruncated = true
	}
	if len(result.ConflictingPaths) == 0 {
		// The bounded merge output was cut before the path list; the
		// conflict is certain even though its paths are not.
		status.ConflictingPathsTruncated = true
	}
	return store.recordMergeability(ctx, job, status)
}
