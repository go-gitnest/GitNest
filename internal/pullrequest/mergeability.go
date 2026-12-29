package pullrequest

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ConflictState is the mergeability computation state for one base/head pair.
// Unknown means the computation for the current pair has not finished (or
// has not run); it is never a synonym for mergeable, and readers must be
// able to tell it apart from conflicting.
type ConflictState string

const (
	ConflictUnknown     ConflictState = "unknown"
	ConflictMergeable   ConflictState = "mergeable"
	ConflictConflicting ConflictState = "conflicting"
)

// ConflictStatus is the durable result of one mergeability computation,
// pinned to the exact base and head object IDs it was computed against. A
// status whose object IDs do not match the pull request's current comparison
// describes a stale pair and must be read as unknown (see
// conflictStatusFor); the zero value is unknown.
type ConflictStatus struct {
	State            ConflictState
	BaseOID          string
	HeadOID          string
	ConflictingPaths []string
	// ConflictingPathsTruncated reports that more paths conflict than the
	// stored list holds, or that the bounded merge output was cut before
	// the path list could be read.
	ConflictingPathsTruncated bool
	// ComputedAt is when the computation finished; zero while unknown.
	ComputedAt time.Time
	// Guidance carries the local resolution commands. It is derived from
	// the pull request's refs at read time, never stored.
	Guidance ConflictGuidance
}

// normalized returns the status as it applies to the given current pair: a
// computed result for a different pair, or a state this build does not know,
// reads as unknown for the current pair with no paths carried over. This is
// what keeps a head or base update from ever reporting the previous pair's
// mergeable result while recomputation is pending.
func (s ConflictStatus) normalized(baseOID, headOID string) ConflictStatus {
	if s.BaseOID != baseOID || s.HeadOID != headOID {
		return ConflictStatus{State: ConflictUnknown, BaseOID: baseOID, HeadOID: headOID}
	}
	switch s.State {
	case ConflictMergeable:
		s.ConflictingPaths = nil
		s.ConflictingPathsTruncated = false
	case ConflictConflicting:
		// Keep the path list as stored.
	default:
		return ConflictStatus{State: ConflictUnknown, BaseOID: baseOID, HeadOID: headOID}
	}
	return s
}

// MergeabilitySnapshot contains review, check, and conflict inputs from one
// PR snapshot.
type MergeabilitySnapshot struct {
	// BaseOID is the base tip the snapshot was captured against; the
	// conflict status must have been computed for exactly this pair.
	BaseOID            string
	Reviews            ReviewRequirementSnapshot
	RequiredCheckNames []string
	CheckRuns          []CheckRun
	// Conflicts is the conflict status for the snapshot's base/head pair.
	// The zero value is unknown and blocks the merge gate.
	Conflicts ConflictStatus
}

type CheckBlockReason string

const (
	CheckMissing CheckBlockReason = "missing"
	CheckPending CheckBlockReason = "pending"
	CheckFailed  CheckBlockReason = "failed"
)

type BlockedCheck struct {
	Name       string
	Reason     CheckBlockReason
	Conclusion CheckConclusion
}

// MergeabilityEvaluation explains which of the review, check, and conflict
// gates block a merge at HeadOID. Lifecycle and repository access are checked
// by the merge service.
type MergeabilityEvaluation struct {
	HeadOID       string
	Mergeable     bool
	Reviews       ReviewRequirementEvaluation
	BlockedChecks []BlockedCheck
	// ConflictState distinguishes a pending computation (unknown) from a
	// computed conflict; both block Mergeable.
	ConflictState    ConflictState
	Conflicting      bool
	ConflictingPaths []string
}

// EvaluateMergeability combines a captured policy snapshot with its conflict
// status. Only success satisfies a check, and only a computed mergeable
// conflict state satisfies the conflict gate: unknown while computing never
// reports mergeable.
func EvaluateMergeability(snapshot MergeabilitySnapshot) MergeabilityEvaluation {
	conflicts := snapshot.Conflicts.normalized(snapshot.BaseOID, snapshot.Reviews.HeadOID)
	result := MergeabilityEvaluation{
		HeadOID: snapshot.Reviews.HeadOID, Reviews: evaluateReviewRequirement(snapshot.Reviews),
		ConflictState: conflicts.State, Conflicting: conflicts.State == ConflictConflicting,
		ConflictingPaths: conflicts.ConflictingPaths,
	}
	current := make(map[string]CheckRun, len(snapshot.CheckRuns))
	for _, run := range snapshot.CheckRuns {
		if run.HeadOID == result.HeadOID {
			current[run.Name] = run
		}
	}
	for _, name := range snapshot.RequiredCheckNames {
		run, exists := current[name]
		switch {
		case !exists:
			result.BlockedChecks = append(result.BlockedChecks, BlockedCheck{Name: name, Reason: CheckMissing})
		case run.Status != CheckStatusCompleted:
			result.BlockedChecks = append(result.BlockedChecks, BlockedCheck{Name: name, Reason: CheckPending})
		case run.Conclusion != CheckConclusionSuccess:
			result.BlockedChecks = append(result.BlockedChecks, BlockedCheck{Name: name, Reason: CheckFailed, Conclusion: run.Conclusion})
		}
	}
	result.Mergeable = result.Reviews.Satisfied && len(result.BlockedChecks) == 0 &&
		result.ConflictState == ConflictMergeable
	return result
}

var ErrCheckRequirementsUnmet = errors.New("required checks are not satisfied")

type UnsatisfiedCheckRequirementsError struct {
	Evaluation MergeabilityEvaluation
}

func (e *UnsatisfiedCheckRequirementsError) Error() string {
	reasons := make([]string, 0, len(e.Evaluation.BlockedChecks))
	for _, check := range e.Evaluation.BlockedChecks {
		reason := fmt.Sprintf("%q is %s", check.Name, check.Reason)
		if check.Conclusion != "" {
			reason += " (" + string(check.Conclusion) + ")"
		}
		reasons = append(reasons, reason)
	}
	return ErrCheckRequirementsUnmet.Error() + ": " + strings.Join(reasons, ", ")
}

func (e *UnsatisfiedCheckRequirementsError) Unwrap() error { return ErrCheckRequirementsUnmet }
