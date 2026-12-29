package pullrequest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/repository"
)

const (
	mergeTestRepoID = "01920000-0000-7000-8000-000000000091"
	mergeTestForkID = "01920000-0000-7000-8000-000000000092"
)

func TestMergeCommit(t *testing.T) {
	for _, fork := range []bool{false, true} {
		name := "same repository"
		if fork {
			name = "fork"
		}
		t.Run(name, func(t *testing.T) {
			f := newMergeFixture(t, fork, false)
			pr, err := f.service.Merge(context.Background(), f.input)
			if err != nil {
				t.Fatal(err)
			}
			if fork {
				if head := revParseRef(t, f.git.binary, f.git.headPath, "feature"); head != f.git.head {
					t.Fatalf("fork head = %s, want %s", head, f.git.head)
				}
				if err := os.Rename(f.git.headPath, f.git.headPath+".offline"); err != nil {
					t.Fatal(err)
				}
			}
			f.git.assertMerged(t, pr, f.input)
			if f.store.pr.Version != 2 || f.store.pr.mergePending {
				t.Fatalf("stored pull request = %+v", f.store.pr)
			}
			if _, err := f.service.Merge(context.Background(), f.input); !errors.Is(err, ErrAlreadyMerged) {
				t.Fatalf("merge twice = %v, want %v", err, ErrAlreadyMerged)
			}
			if f.runner.updates != 1 {
				t.Fatalf("ref update calls = %d, want 1", f.runner.updates)
			}
			f.git.assertTarget(t, pr.MergeCommitOID)
		})
	}
}

func TestMergeRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*mergeFixture)
		want  error
	}{
		{"closed", func(f *mergeFixture) { f.store.pr.State = StateClosed }, ErrClosedNotMergeable},
		{"draft", func(f *mergeFixture) { f.store.pr.Draft = true }, ErrDraftNotMergeable},
		{"read only", func(f *mergeFixture) { f.access.levels[mergeTestRepoID] = repository.LevelRead }, ErrForbidden},
		{"private repository", func(f *mergeFixture) { delete(f.access.levels, mergeTestRepoID) }, ErrNotFound},
		{"unknown method", func(f *mergeFixture) { f.input.Method = "fast-forward" }, ErrUnsupportedMergeMethod},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMergeFixture(t, false, false)
			tc.setup(&f)
			_, err := f.service.Merge(context.Background(), f.input)
			if !errors.Is(err, tc.want) {
				t.Fatalf("merge = %v, want %v", err, tc.want)
			}
			if (tc.want == ErrForbidden || tc.want == ErrNotFound) && f.store.reads != 0 {
				t.Fatal("merge read the pull request before checking write access")
			}
			f.assertUnpublished(t, f.git.base)
		})
	}
}

func TestMergeRejectsInaccessibleFork(t *testing.T) {
	f := newMergeFixture(t, true, false)
	delete(f.access.levels, mergeTestForkID)
	if _, err := f.service.Merge(context.Background(), f.input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("merge = %v, want %v", err, ErrNotFound)
	}
	f.assertUnpublished(t, f.git.base)
}

func TestMergeRefMovedAfterVerification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fork, head bool
		deleted    bool
	}{
		{name: "base deleted", deleted: true},
		{name: "head force-pushed", head: true},
		{name: "fork head force-pushed", fork: true, head: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMergeFixture(t, tc.fork, false)
			var pushedHead string
			want := ErrBaseRefMoved
			f.runner.beforeUpdate = func() {
				// Check the expected head in the ref transaction (or under the
				// fork ref lock), after the service's initial verification.
				if tc.head {
					pushedHead = commitFixture(t, f.git.binary, f.git.headPath, "feature", "head force-pushed\n", f.git.common)
				} else {
					f.git.git(t, f.git.basePath, "", "update-ref", "-d", "refs/heads/main", f.git.base)
				}
			}
			if tc.head {
				want = ErrHeadRefMoved
			}
			if _, err := f.service.Merge(t.Context(), f.input); !errors.Is(err, want) {
				t.Fatalf("merge = %v, want %v", err, want)
			}
			if tc.deleted {
				if target := f.git.git(t, f.git.basePath, "", "for-each-ref", "refs/heads/main"); target != "" {
					t.Fatalf("deleted base reappeared as %s", target)
				}
			} else {
				f.git.assertTarget(t, f.git.base)
				if got := revParseRef(t, f.git.binary, f.git.headPath, "feature"); got != pushedHead {
					t.Fatalf("head = %s, want %s", got, pushedHead)
				}
			}
			if f.store.pr.State != StateOpen || f.store.pr.mergePending || f.store.pr.MergeCommitOID != "" {
				t.Fatalf("stored pull request after refusal = %+v", f.store.pr)
			}
		})
	}
}

func TestMergeRetryAfterBasePush(t *testing.T) {
	f := newMergeFixture(t, false, false)
	ctx := t.Context()
	var pushed string
	// The fixture moves the real target ref after verification. The
	// expected-old check in Git must refuse to overwrite the pushed commit.
	f.runner.beforeUpdate = func() {
		pushed = commitFixture(t, f.git.binary, f.git.basePath, "main", "base pushed\n", f.git.base)
	}
	if _, err := f.service.Merge(ctx, f.input); !errors.Is(err, ErrBaseRefMoved) {
		t.Fatalf("raced merge = %v, want %v", err, ErrBaseRefMoved)
	}
	f.git.assertTarget(t, pushed)
	if f.store.pr.State != StateOpen || f.store.pr.mergePending || f.store.pr.MergeCommitOID != "" || f.store.pr.Version != 1 {
		t.Fatalf("stored pull request after refusal = %+v", f.store.pr)
	}

	f.runner.beforeUpdate = nil
	if _, err := f.service.Merge(ctx, f.input); !errors.Is(err, ErrBaseRefMoved) || f.runner.updates != 1 {
		t.Fatalf("retry with stale comparison = %v, ref update calls = %d", err, f.runner.updates)
	}
	comparisons := NewComparisonService(f.access, f.runner, f.git.layout)
	lifecycleStore := newLifecycleStoreFake()
	lifecycleStore.rows[f.input.Number] = f.store.pr
	lifecycle := NewLifecycleService(f.access, lifecycleStore, comparisons)
	refreshed, err := lifecycle.SynchronizeComparison(ctx, RefreshComparisonInput{
		Actor: f.input.Actor, RepositoryID: f.input.RepositoryID, Number: f.input.Number,
	})
	if err != nil || refreshed.ResolvedBaseOID != pushed || refreshed.ResolvedHeadOID != f.git.head || refreshed.Version != 2 {
		t.Fatalf("refreshed pull request = %+v, %v", refreshed, err)
	}
	f.store.pr = refreshed
	merged, err := f.service.Merge(ctx, f.input)
	if err != nil {
		t.Fatal(err)
	}
	f.git.base = pushed
	f.git.assertMerged(t, merged, f.input)
}

func TestMergeTargetMismatchAfterPublication(t *testing.T) {
	f := newMergeFixture(t, false, false)
	ctx := t.Context()
	var pushed string
	f.runner.afterUpdate = func() {
		// A fast-forward preserves the published merge in history while
		// making the target tip differ from the journaled result.
		pushed = commitFixture(t, f.git.binary, f.git.basePath, "main", "base pushed after publication\n", f.store.attempt.CommitOID)
	}
	if _, err := f.service.Merge(ctx, f.input); !errors.Is(err, ErrMergeTargetMismatch) || !errors.Is(err, ErrMergePending) {
		t.Fatalf("merge = %v, want %v with %v", err, ErrMergeTargetMismatch, ErrMergePending)
	}
	f.git.assertTarget(t, pushed)
	if f.store.pr.State != StateOpen || !f.store.pr.mergePending || f.store.pr.MergeCommitOID != "" || f.store.attempt.CommitOID == "" {
		t.Fatalf("pull request after target mismatch = %+v, attempt = %+v", f.store.pr, f.store.attempt)
	}
	journaled := f.store.attempt.CommitOID
	pr, err := f.service.ReconcileMerge(ctx, GetInput{Actor: f.input.Actor, RepositoryID: f.input.RepositoryID, Number: f.input.Number})
	if err != nil || pr.State != StateMerged || pr.MergeCommitOID != journaled || f.runner.updates != 1 {
		t.Fatalf("reconciled pull request = %+v, ref update calls = %d, err = %v", pr, f.runner.updates, err)
	}
	f.git.assertTarget(t, pushed)
}

func TestMergeConflictLeavesTargetUntouched(t *testing.T) {
	for _, method := range []MergeMethod{MergeMethodCommit, MergeMethodSquash, MergeMethodRebase} {
		t.Run(string(method), func(t *testing.T) {
			f := newMergeFixture(t, false, true)
			f.input.Method = method
			f.store.methods = AllowedMergeMethods{MergeCommit: true, Squash: true, Rebase: true}
			f.assertMergeConflict(t)
		})
	}
}

func TestMergeReviewRequirement(t *testing.T) {
	for _, beforePublication := range []bool{false, true} {
		name := "before computing merge"
		if beforePublication {
			name = "policy changes during merge"
		}
		t.Run(name, func(t *testing.T) {
			f := newMergeFixture(t, false, false)
			policy := ReviewRequirement{MinimumApprovals: 1, RequiredReviewers: []RequiredReviewer{
				{UserID: "reviewer", Username: "requested-reviewer"},
			}}
			if beforePublication {
				f.runner.afterCreate = func() { f.store.requirement = policy }
			} else {
				f.store.requirement = policy
			}
			_, err := f.service.Merge(context.Background(), f.input)
			var refusal *UnsatisfiedReviewRequirementError
			if !errors.Is(err, ErrReviewRequirementUnmet) || !errors.As(err, &refusal) ||
				refusal.Evaluation.MissingApprovals != 1 || refusal.Evaluation.HeadOID != f.git.head ||
				len(refusal.Evaluation.MissingReviewers) != 1 || refusal.Evaluation.MissingReviewers[0] != policy.RequiredReviewers[0] {
				t.Fatalf("merge = %v, evaluation = %+v", err, refusal)
			}
			f.assertUnpublished(t, f.git.base)
		})
	}
}

func TestMergeCheckRequirements(t *testing.T) {
	for _, name := range []string{"stale passing check", "check fails before publication"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newMergeFixture(t, false, false)
			f.store.requiredChecks = []string{"build"}
			passing := CheckRun{Name: "build", HeadOID: f.git.head, Status: CheckStatusCompleted, Conclusion: CheckConclusionSuccess}
			want := BlockedCheck{Name: "build", Reason: CheckMissing}
			if name == "stale passing check" {
				stale := passing
				stale.HeadOID = f.git.common
				f.store.checkRuns = []CheckRun{stale}
			} else {
				f.store.checkRuns = []CheckRun{passing}
				f.store.afterPrepare = func() { f.store.checkRuns[0].Conclusion = CheckConclusionFailure }
				want.Reason, want.Conclusion = CheckFailed, CheckConclusionFailure
			}
			_, err := f.service.Merge(ctx, f.input)
			var refusal *UnsatisfiedCheckRequirementsError
			if !errors.Is(err, ErrCheckRequirementsUnmet) || !errors.As(err, &refusal) ||
				!slices.Equal(refusal.Evaluation.BlockedChecks, []BlockedCheck{want}) || !strings.Contains(err.Error(), "build") {
				t.Fatalf("merge = %v, evaluation = %+v, want %+v", err, refusal, want)
			}
			f.assertUnpublished(t, f.git.base)

			f.store.afterPrepare = nil
			f.store.checkRuns = []CheckRun{passing}
			if merged, err := f.service.Merge(ctx, f.input); err != nil || merged.State != StateMerged {
				t.Fatalf("merge with current passing check = %+v, %v", merged, err)
			}
		})
	}
}

func TestMergeRechecksWriteAccess(t *testing.T) {
	f := newMergeFixture(t, false, false)
	f.store.afterPrepare = func() { f.access.levels[mergeTestRepoID] = repository.LevelRead }
	if _, err := f.service.Merge(context.Background(), f.input); !errors.Is(err, ErrForbidden) {
		t.Fatalf("merge = %v, want %v", err, ErrForbidden)
	}
	f.assertUnpublished(t, f.git.base)
}

func TestReconcileMergeAfterRefUpdate(t *testing.T) {
	for _, method := range []MergeMethod{MergeMethodCommit, MergeMethodSquash, MergeMethodRebase} {
		t.Run(string(method), func(t *testing.T) {
			testReconcileMergeAfterRefUpdate(t, method)
		})
	}
}

func testReconcileMergeAfterRefUpdate(t *testing.T, method MergeMethod) {
	t.Helper()
	f := newMergeFixture(t, false, false)
	f.store.methods = AllowedMergeMethods{MergeCommit: true, Squash: true, Rebase: true}
	f.input.Method = method
	if method == MergeMethodRebase {
		f.store.pr.ResolvedHeadOID = f.git.appendHeadCommit(t)
	}
	ctx := context.Background()
	f.store.failAfterPublish = true
	if _, err := f.service.Merge(ctx, f.input); !errors.Is(err, ErrMergePending) {
		t.Fatalf("interrupted merge = %v, want %v", err, ErrMergePending)
	}
	pending := f.store.attempt
	if f.store.pr.State != StateOpen || !f.store.pr.mergePending || pending.CommitOID == "" || pending.Method != method {
		t.Fatalf("interrupted state = %+v, attempt = %+v", f.store.pr, pending)
	}
	if method == MergeMethodRebase &&
		(len(pending.ReplayedCommitOIDs) != 2 || pending.ReplayedCommitOIDs[1] != pending.CommitOID) {
		t.Fatalf("interrupted replay = %+v", pending)
	}
	f.git.assertTarget(t, pending.CommitOID)
	if _, err := f.service.Merge(ctx, f.input); !errors.Is(err, ErrMergePending) {
		t.Fatalf("retry before reconcile = %v, want %v", err, ErrMergePending)
	}

	// A subsequent commit keeps the published merge reachable. Recovery
	// should record the original merge, even after the branch advances.
	pushed := commitFixture(t, f.git.binary, f.git.basePath, "main", "subsequent commit\n", pending.CommitOID)
	f.store.methods = AllowedMergeMethods{}
	service := NewMergeService(f.access, f.store, f.runner, f.git.layout)
	recovery := GetInput{Actor: repository.User("recovery-user", false), RepositoryID: f.input.RepositoryID, Number: f.input.Number}
	for range 2 {
		pr, err := service.ReconcileMerge(ctx, recovery)
		if err != nil || pr.State != StateMerged || pr.MergeMethod != method || pr.MergeCommitOID != pending.CommitOID ||
			!slices.Equal(pr.ReplayedCommitOIDs, pending.ReplayedCommitOIDs) ||
			pr.MergedAt == nil || !pr.MergedAt.Equal(pending.MergedAt) || pr.MergedBy != f.input.Actor.UserID || pr.Version != 2 {
			t.Fatalf("reconciled pull request = %+v, %v", pr, err)
		}
	}
	f.git.assertTarget(t, pushed)
	if f.runner.updates != 1 {
		t.Fatal("reconciliation published a second merge")
	}
}

type mergeFixture struct {
	git     mergeGitFixture
	service *MergeService
	runner  *mergeTestRunner
	access  *lifecycleAccessFake
	store   *mergeTestStore
	input   MergeInput
}

func newMergeFixture(t *testing.T, fork, conflict bool) mergeFixture {
	t.Helper()
	headID := mergeTestRepoID
	if fork {
		headID = mergeTestForkID
	}
	git := newMergeGitFixture(t, mergeTestRepoID, headID, conflict)
	input := mergeTestInput(repository.User(testUserID, false), mergeTestRepoID, 1)
	access := &lifecycleAccessFake{levels: map[string]repository.Level{mergeTestRepoID: repository.LevelWrite, mergeTestForkID: repository.LevelRead}}
	store := &mergeTestStore{methods: AllowedMergeMethods{MergeCommit: true}, pr: PullRequest{
		ID: "pr", Number: input.Number, RepositoryID: input.RepositoryID, HeadRepositoryID: headID,
		AuthorID: "author", Title: "Join the branches", BaseRef: "main", HeadRef: "feature",
		ResolvedBaseOID: git.base, ResolvedHeadOID: git.head, MergeBaseOID: git.common, State: StateOpen, Version: 1,
	}}
	runner := &mergeTestRunner{Runner: git.runner}
	return mergeFixture{git: git, service: NewMergeService(access, store, runner, git.layout), runner: runner, access: access, store: store, input: input}
}

func (f mergeFixture) assertUnpublished(t *testing.T, base string) {
	t.Helper()
	f.git.assertTarget(t, base)
	if f.runner.updates != 0 || f.store.pr.mergePending || f.store.pr.MergeCommitOID != "" {
		t.Fatalf("ref update calls = %d, stored pull request = %+v", f.runner.updates, f.store.pr)
	}
}

func mergeTestInput(actor repository.Principal, repositoryID string, number int64) MergeInput {
	return MergeInput{
		Actor: actor, RepositoryID: repositoryID, Number: number, Method: MergeMethodCommit,
		Author:    platformgit.CommitIdentity{Name: "Recorded Author", Email: "author@example.com"},
		Committer: platformgit.CommitIdentity{Name: "Recorded Committer", Email: "committer@example.com"},
	}
}

type mergeGitFixture struct {
	binary, basePath, headPath   string
	common, base, head, headFile string
	layout                       *storage.Layout
	runner                       *platformgit.Runner
}

func newMergeGitFixture(t *testing.T, baseID, headID string, conflict bool) mergeGitFixture {
	t.Helper()
	root := t.TempDir()
	layout, err := storage.NewLayout(filepath.Join(root, "repositories"), filepath.Join(root, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	basePath, err := layout.EnsureRepository(baseID)
	if err != nil {
		t.Fatal(err)
	}
	binary := testGitBinary(t)
	initBareRepository(t, binary, basePath)
	common := commitFixture(t, binary, basePath, "main", "common\n", "")
	base := commitFixture(t, binary, basePath, "main", "base work\n", common)
	headPath := basePath
	if headID != baseID {
		if err := layout.CopyRepository(context.Background(), baseID, headID); err != nil {
			t.Fatal(err)
		}
		headPath, err = layout.RepositoryPath(headID)
		if err != nil {
			t.Fatal(err)
		}
	}
	runner, err := platformgit.NewRunner(binary, layout, 1)
	if err != nil {
		t.Fatal(err)
	}
	f := mergeGitFixture{binary: binary, layout: layout, runner: runner, basePath: basePath, headPath: headPath, base: base, common: common}
	if conflict {
		f.head = commitFixture(t, binary, headPath, "feature", "conflicting work\n", common)
	} else {
		blob := f.git(t, headPath, "head work\n", "hash-object", "-w", "--stdin")
		f.headFile = "100644 blob " + blob + "\thead.txt"
		baseFile := f.git(t, headPath, "", "ls-tree", common)
		tree := f.git(t, headPath, baseFile+"\n"+f.headFile+"\n", "mktree")
		f.head = f.git(t, headPath, "", "commit-tree", tree, "-p", common, "-m", "head")
		f.git(t, headPath, "", "update-ref", "refs/heads/feature", f.head)
	}
	return f
}

func (f mergeGitFixture) git(t *testing.T, path, input string, args ...string) string {
	t.Helper()
	return f.gitWithEnv(t, path, input, nil, args...)
}

func (f mergeGitFixture) gitWithEnv(t *testing.T, path, input string, extra map[string]string, args ...string) string {
	t.Helper()
	cmd := exec.Command(f.binary, args...)
	cmd.Dir = path
	env := map[string]string{
		"GIT_AUTHOR_NAME": "Fixture", "GIT_AUTHOR_EMAIL": "fixture@example.com",
		"GIT_COMMITTER_NAME": "Fixture", "GIT_COMMITTER_EMAIL": "fixture@example.com",
	}
	for name, value := range extra {
		env[name] = value
	}
	cmd.Env = platformgit.Environment(env)
	cmd.Stdin = strings.NewReader(input)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSuffix(string(output), "\n")
}

func (f mergeGitFixture) assertTarget(t *testing.T, want string) {
	t.Helper()
	if got := revParseRef(t, f.binary, f.basePath, "main"); got != want {
		t.Fatalf("target = %s, want %s", got, want)
	}
}

func (f mergeGitFixture) assertMerged(t *testing.T, pr PullRequest, input MergeInput) {
	t.Helper()
	if pr.State != StateMerged || pr.MergeMethod != MergeMethodCommit || pr.MergeCommitOID == "" ||
		len(pr.ReplayedCommitOIDs) != 0 || pr.MergedAt == nil || pr.MergedBy != input.Actor.UserID {
		t.Fatalf("merged pull request = %+v", pr)
	}
	f.assertTarget(t, pr.MergeCommitOID)
	if got := f.git(t, f.basePath, "", "rev-list", "--count", "--merges", "refs/heads/main"); got != "1" {
		t.Fatalf("reachable merge count = %s, want 1", got)
	}
	want := fmt.Sprintf("%s %s\n%s <%s>\n%s <%s>\n%d %d\n%s (#%d)",
		f.base, f.head, input.Author.Name, input.Author.Email, input.Committer.Name, input.Committer.Email,
		pr.MergedAt.Unix(), pr.MergedAt.Unix(), pr.Title, pr.Number)
	if got := f.git(t, f.basePath, "", "show", "-s", "--format=%P%n%an <%ae>%n%cn <%ce>%n%at %ct%n%s", pr.MergeCommitOID); got != want {
		t.Fatalf("commit metadata = %q, want %q", got, want)
	}
	baseFile := f.git(t, f.basePath, "", "ls-tree", f.base)
	if got := f.git(t, f.basePath, "", "ls-tree", pr.MergeCommitOID); got != baseFile+"\n"+f.headFile {
		t.Fatalf("merged tree = %q", got)
	}
}

type mergeTestRunner struct {
	*platformgit.Runner
	afterCreate, beforeUpdate, afterUpdate func()
	updates                                int
}

func (r *mergeTestRunner) CreateMergeCommit(ctx context.Context, req platformgit.MergeCommitRequest) (string, error) {
	oid, err := r.Runner.CreateMergeCommit(ctx, req)
	if err == nil && r.afterCreate != nil {
		r.afterCreate()
	}
	return oid, err
}

func (r *mergeTestRunner) UpdateMergeRef(ctx context.Context, req platformgit.MergeRefUpdate) error {
	r.updates++
	if r.beforeUpdate != nil {
		r.beforeUpdate()
	}
	err := r.Runner.UpdateMergeRef(ctx, req)
	if err == nil && r.afterUpdate != nil {
		r.afterUpdate()
	}
	return err
}

type mergeTestStore struct {
	pr PullRequest
	// conflicts overrides the snapshot conflict status; nil reports a
	// computed mergeable result for the current pair, as the worker
	// would have stored.
	conflicts        *ConflictStatus
	attempt          MergeAttempt
	requirement      ReviewRequirement
	requiredChecks   []string
	checkRuns        []CheckRun
	methods          AllowedMergeMethods
	afterPrepare     func()
	failAfterPublish bool
	reads            int
}

func (s *mergeTestStore) GetAllowedMergeMethods(context.Context, string) (AllowedMergeMethods, error) {
	return s.methods, nil
}

func (s *mergeTestStore) SetAllowedMergeMethods(_ context.Context, input StoreSetAllowedMergeMethods) (AllowedMergeMethods, error) {
	s.methods = input.Methods
	return s.methods, nil
}

func (s *mergeTestStore) Get(_ context.Context, repositoryID string, number int64) (PullRequest, error) {
	s.reads++
	if repositoryID != s.pr.RepositoryID || number != s.pr.Number {
		return PullRequest{}, ErrNotFound
	}
	return s.pr, nil
}

func (s *mergeTestStore) snapshot() MergeabilitySnapshot {
	conflicts := ConflictStatus{
		State: ConflictMergeable, BaseOID: s.pr.ResolvedBaseOID, HeadOID: s.pr.ResolvedHeadOID,
	}
	if s.conflicts != nil {
		conflicts = *s.conflicts
	}
	return MergeabilitySnapshot{
		BaseOID:            s.pr.ResolvedBaseOID,
		Reviews:            ReviewRequirementSnapshot{HeadOID: s.pr.ResolvedHeadOID, AuthorID: s.pr.AuthorID, Requirement: s.requirement},
		RequiredCheckNames: s.requiredChecks, CheckRuns: s.checkRuns, Conflicts: conflicts,
	}
}

func (s *mergeTestStore) LoadMergeabilitySnapshot(context.Context, string, int64) (MergeabilitySnapshot, error) {
	return s.snapshot(), nil
}

func (s *mergeTestStore) PrepareMerge(_ context.Context, pr PullRequest, attempt MergeAttempt) error {
	if err := s.pr.Mergeable(); err != nil {
		return err
	}
	if s.pr.Version != pr.Version {
		return ErrConflict
	}
	s.pr.mergePending, s.attempt = true, attempt
	if s.afterPrepare != nil {
		s.afterPrepare()
	}
	return nil
}

func (s *mergeTestStore) CompleteMerge(_ context.Context, _ string, _ int64, attemptID string, publish MergePublication) (PullRequest, error) {
	if attemptID != "" && s.attempt.ID != attemptID {
		return PullRequest{}, ErrConflict
	}
	if !s.pr.mergePending {
		return s.pr, nil
	}
	applied, err := publish(nil, s.pr, s.attempt, s.snapshot(), s.methods)
	if err != nil {
		return PullRequest{}, err
	}
	if applied && s.failAfterPublish {
		s.failAfterPublish = false
		return PullRequest{}, errors.New("interrupted after publishing merge")
	}
	if applied {
		s.pr.State, s.pr.MergeCommitOID = StateMerged, s.attempt.CommitOID
		s.pr.MergeMethod, s.pr.ReplayedCommitOIDs = s.attempt.Method, s.attempt.ReplayedCommitOIDs
		at := s.attempt.MergedAt
		s.pr.MergedAt, s.pr.MergedBy = &at, s.attempt.ActorID
		s.pr.Version++
	}
	s.pr.mergePending, s.attempt = false, MergeAttempt{}
	return s.pr, nil
}
