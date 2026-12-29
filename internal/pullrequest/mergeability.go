package pullrequest

import (
	"errors"
	"fmt"
	"strings"
)

// MergeabilitySnapshot contains review and check inputs from one PR snapshot.
type MergeabilitySnapshot struct {
	Reviews            ReviewRequirementSnapshot
	RequiredCheckNames []string
	CheckRuns          []CheckRun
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
	Conflicting   bool
}

// EvaluateMergeability combines a captured policy snapshot with the conflict
// result from comparing its base and head. Only success satisfies a check.
func EvaluateMergeability(snapshot MergeabilitySnapshot, conflicting bool) MergeabilityEvaluation {
	result := MergeabilityEvaluation{
		HeadOID: snapshot.Reviews.HeadOID, Reviews: evaluateReviewRequirement(snapshot.Reviews), Conflicting: conflicting,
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
	result.Mergeable = result.Reviews.Satisfied && len(result.BlockedChecks) == 0 && !result.Conflicting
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
