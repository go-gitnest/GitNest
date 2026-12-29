package pullrequest

import (
	"slices"
	"strings"
	"testing"
)

func TestEvaluateMergeability(t *testing.T) {
	oldHead := strings.Repeat("a", 40)
	baseOID := strings.Repeat("d", 40)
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

	mergeable := ConflictStatus{State: ConflictMergeable, BaseOID: baseOID, HeadOID: checkTestHead}
	conflicting := ConflictStatus{
		State: ConflictConflicting, BaseOID: baseOID, HeadOID: checkTestHead,
		ConflictingPaths: []string{"file.txt"},
	}
	unknown := ConflictStatus{State: ConflictUnknown, BaseOID: baseOID, HeadOID: checkTestHead}
	staleMergeable := ConflictStatus{State: ConflictMergeable, BaseOID: baseOID, HeadOID: oldHead}
	staleBaseMergeable := ConflictStatus{State: ConflictMergeable, BaseOID: oldHead, HeadOID: checkTestHead}

	for _, tc := range []struct {
		name          string
		runs          []CheckRun
		wantBlocked   []BlockedCheck
		missingReview bool
		conflicts     ConflictStatus
		wantState     ConflictState
	}{
		{name: "passing with stale and optional failures", runs: []CheckRun{passing, staleFailure, optionalFailure}, conflicts: mergeable, wantState: ConflictMergeable},
		{name: "missing", wantBlocked: []BlockedCheck{{Name: "build", Reason: CheckMissing}}, conflicts: mergeable, wantState: ConflictMergeable},
		{name: "stale pass does not satisfy new head", runs: []CheckRun{stalePass}, wantBlocked: []BlockedCheck{{Name: "build", Reason: CheckMissing}}, conflicts: mergeable, wantState: ConflictMergeable},
		{name: "pending", runs: []CheckRun{pending, stalePass}, wantBlocked: []BlockedCheck{{Name: "build", Reason: CheckPending}}, conflicts: mergeable, wantState: ConflictMergeable},
		{name: "failing", runs: []CheckRun{failed, stalePass}, wantBlocked: []BlockedCheck{{Name: "build", Reason: CheckFailed, Conclusion: CheckConclusionFailure}}, conflicts: mergeable, wantState: ConflictMergeable},
		{name: "cancelled", runs: []CheckRun{cancelled}, wantBlocked: []BlockedCheck{{Name: "build", Reason: CheckFailed, Conclusion: CheckConclusionCancelled}}, conflicts: mergeable, wantState: ConflictMergeable},
		{name: "missing review", runs: []CheckRun{passing}, missingReview: true, conflicts: mergeable, wantState: ConflictMergeable},
		{name: "conflict blocks passing reviews and checks", runs: []CheckRun{passing}, conflicts: conflicting, wantState: ConflictConflicting},
		{name: "unknown while computing never reports mergeable", runs: []CheckRun{passing}, conflicts: unknown, wantState: ConflictUnknown},
		{name: "missing computation is unknown", runs: []CheckRun{passing}, wantState: ConflictUnknown},
		{name: "stale head result is unknown for the new head", runs: []CheckRun{passing}, conflicts: staleMergeable, wantState: ConflictUnknown},
		{name: "stale base result is unknown for the new base", runs: []CheckRun{passing}, conflicts: staleBaseMergeable, wantState: ConflictUnknown},
		{name: "all gates block", runs: []CheckRun{pending}, wantBlocked: []BlockedCheck{{Name: "build", Reason: CheckPending}}, missingReview: true, conflicts: conflicting, wantState: ConflictConflicting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reviews := ReviewRequirementSnapshot{HeadOID: checkTestHead, Requirement: ReviewRequirement{MinimumApprovals: 1}}
			if !tc.missingReview {
				reviews.Reviews = []Review{{ReviewerID: "reviewer", State: ReviewStateApproved, HeadOID: checkTestHead}}
			}
			result := EvaluateMergeability(MergeabilitySnapshot{
				BaseOID: baseOID, Reviews: reviews, RequiredCheckNames: []string{"build"},
				CheckRuns: tc.runs, Conflicts: tc.conflicts,
			})
			wantMergeable := tc.wantState == ConflictMergeable && !tc.missingReview && len(tc.wantBlocked) == 0
			if result.HeadOID != checkTestHead || result.ConflictState != tc.wantState ||
				result.Conflicting != (tc.wantState == ConflictConflicting) ||
				result.Reviews.Satisfied == tc.missingReview ||
				result.Mergeable != wantMergeable || !slices.Equal(result.BlockedChecks, tc.wantBlocked) {
				t.Fatalf("evaluation = %+v, want state %s, mergeable %t and blocked checks %+v",
					result, tc.wantState, wantMergeable, tc.wantBlocked)
			}
			if tc.wantState == ConflictConflicting &&
				!slices.Equal(result.ConflictingPaths, []string{"file.txt"}) {
				t.Fatalf("conflicting paths = %v, want [file.txt]", result.ConflictingPaths)
			}
			if tc.wantState == ConflictUnknown && len(result.ConflictingPaths) != 0 {
				t.Fatalf("unknown carried stale paths %v", result.ConflictingPaths)
			}
		})
	}
}
