package pullrequest

import (
	"slices"
	"strings"
	"testing"
)

func TestEvaluateMergeability(t *testing.T) {
	oldHead := strings.Repeat("a", 40)
	passing := CheckRun{Name: "build", HeadOID: checkTestHead, Status: CheckStatusCompleted, Conclusion: CheckConclusionSuccess}
	stalePass := passing
	stalePass.HeadOID = oldHead
	pending := CheckRun{Name: "build", HeadOID: checkTestHead, Status: CheckStatusInProgress}
	failed := CheckRun{Name: "build", HeadOID: checkTestHead, Status: CheckStatusCompleted, Conclusion: CheckConclusionFailure}
	optionalFailure := failed
	optionalFailure.Name = "optional"
	staleFailure := failed
	staleFailure.HeadOID = oldHead
	cancelled := failed
	cancelled.Conclusion = CheckConclusionCancelled

	for _, tc := range []struct {
		name          string
		runs          []CheckRun
		wantBlocked   []BlockedCheck
		missingReview bool
		conflicting   bool
	}{
		{name: "passing with stale and optional failures", runs: []CheckRun{passing, staleFailure, optionalFailure}},
		{name: "missing", wantBlocked: []BlockedCheck{{Name: "build", Reason: CheckMissing}}},
		{name: "stale pass does not satisfy new head", runs: []CheckRun{stalePass}, wantBlocked: []BlockedCheck{{Name: "build", Reason: CheckMissing}}},
		{name: "pending", runs: []CheckRun{pending, stalePass}, wantBlocked: []BlockedCheck{{Name: "build", Reason: CheckPending}}},
		{name: "failing", runs: []CheckRun{failed, stalePass}, wantBlocked: []BlockedCheck{{Name: "build", Reason: CheckFailed, Conclusion: CheckConclusionFailure}}},
		{name: "cancelled", runs: []CheckRun{cancelled}, wantBlocked: []BlockedCheck{{Name: "build", Reason: CheckFailed, Conclusion: CheckConclusionCancelled}}},
		{name: "missing review", runs: []CheckRun{passing}, missingReview: true},
		{name: "conflict", runs: []CheckRun{passing}, conflicting: true},
		{name: "all gates block", runs: []CheckRun{pending}, wantBlocked: []BlockedCheck{{Name: "build", Reason: CheckPending}}, missingReview: true, conflicting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reviews := ReviewRequirementSnapshot{HeadOID: checkTestHead, Requirement: ReviewRequirement{MinimumApprovals: 1}}
			if !tc.missingReview {
				reviews.Reviews = []Review{{ReviewerID: "reviewer", State: ReviewStateApproved, HeadOID: checkTestHead}}
			}
			result := EvaluateMergeability(MergeabilitySnapshot{
				Reviews: reviews, RequiredCheckNames: []string{"build"}, CheckRuns: tc.runs,
			}, tc.conflicting)
			wantMergeable := !tc.conflicting && !tc.missingReview && len(tc.wantBlocked) == 0
			if result.HeadOID != checkTestHead || result.Conflicting != tc.conflicting || result.Reviews.Satisfied == tc.missingReview ||
				result.Mergeable != wantMergeable || !slices.Equal(result.BlockedChecks, tc.wantBlocked) {
				t.Fatalf("evaluation = %+v, want mergeable %t and blocked checks %+v", result, wantMergeable, tc.wantBlocked)
			}
		})
	}
}
