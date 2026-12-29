package pullrequest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/repository"
)

func TestSquashAndRebaseMerge(t *testing.T) {
	for _, method := range []MergeMethod{MergeMethodSquash, MergeMethodRebase} {
		for _, fork := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fork=%t", method, fork), func(t *testing.T) {
				f := newMergeFixture(t, fork, false)
				first := f.git.head
				second := f.git.appendHeadCommit(t)
				f.store.pr.ResolvedHeadOID = second
				f.input.Method = method
				f.store.methods = AllowedMergeMethods{MergeCommit: true, Squash: true, Rebase: true}
				ctx := context.Background()
				pr, err := f.service.Merge(ctx, f.input)
				if err != nil {
					t.Fatal(err)
				}
				if head := revParseRef(t, f.git.binary, f.git.headPath, "feature"); head != second {
					t.Fatalf("source branch = %s, want %s", head, second)
				}
				if fork {
					if err := os.Rename(f.git.headPath, f.git.headPath+".offline"); err != nil {
						t.Fatal(err)
					}
				}
				f.git.assertLinearMerge(t, pr, f.input, []string{first, second})
				if f.store.pr.MergeMethod != method || f.store.pr.State != StateMerged {
					t.Fatalf("stored pull request = %+v", f.store.pr)
				}
				if _, err := f.service.Merge(ctx, f.input); !errors.Is(err, ErrAlreadyMerged) {
					t.Fatalf("merge twice = %v, want %v", err, ErrAlreadyMerged)
				}
				f.git.assertTarget(t, pr.MergeCommitOID)
				if f.runner.updates != 1 {
					t.Fatalf("ref update calls = %d, want 1", f.runner.updates)
				}
			})
		}
	}
}

func TestDisabledMergeMethodsLeaveTargetUntouched(t *testing.T) {
	for _, tc := range []struct {
		method  MergeMethod
		allowed AllowedMergeMethods
	}{
		{MergeMethodCommit, AllowedMergeMethods{Squash: true, Rebase: true}},
		{MergeMethodSquash, AllowedMergeMethods{MergeCommit: true, Rebase: true}},
		{MergeMethodRebase, AllowedMergeMethods{MergeCommit: true, Squash: true}},
	} {
		t.Run(string(tc.method), func(t *testing.T) {
			f := newMergeFixture(t, false, false)
			f.input.Method, f.store.methods = tc.method, tc.allowed
			if _, err := f.service.Merge(context.Background(), f.input); !errors.Is(err, ErrMergeMethodDisabled) {
				t.Fatalf("merge = %v, want %v", err, ErrMergeMethodDisabled)
			}
			f.assertUnpublished(t, f.git.base)
		})
	}
}

func TestMergeRechecksAllowedMergeMethods(t *testing.T) {
	f := newMergeFixture(t, false, false)
	f.input.Method = MergeMethodRebase
	f.store.methods = AllowedMergeMethods{MergeCommit: true, Rebase: true}
	f.store.afterPrepare = func() { f.store.methods.Rebase = false }
	if _, err := f.service.Merge(context.Background(), f.input); !errors.Is(err, ErrMergeMethodDisabled) {
		t.Fatalf("merge after disabling selected method = %v, want %v", err, ErrMergeMethodDisabled)
	}
	f.assertUnpublished(t, f.git.base)
}

func TestAllowedMergeMethodsChangeRequiresAdmin(t *testing.T) {
	f := newMergeFixture(t, false, false)
	ctx := context.Background()
	input := SetAllowedMergeMethodsInput{
		Actor: f.input.Actor, RepositoryID: f.input.RepositoryID, Methods: AllowedMergeMethods{Squash: true},
	}
	if _, err := f.service.SetAllowedMergeMethods(ctx, input); !errors.Is(err, ErrForbidden) {
		t.Fatalf("write access changing merge methods = %v, want %v", err, ErrForbidden)
	}
	if got, err := f.service.GetAllowedMergeMethods(ctx, input.Actor, input.RepositoryID); err != nil ||
		got != (AllowedMergeMethods{MergeCommit: true}) {
		t.Fatalf("methods after denied change = %+v, %v", got, err)
	}
	f.access.levels[mergeTestRepoID] = repository.LevelAdmin
	if got, err := f.service.SetAllowedMergeMethods(ctx, input); err != nil || got != input.Methods {
		t.Fatalf("admin changing merge methods = %+v, %v", got, err)
	}
	f.access.levels[mergeTestRepoID] = repository.LevelWrite
	f.input.Method = ""
	pr, err := f.service.Merge(ctx, f.input)
	if err != nil || pr.MergeMethod != MergeMethodSquash {
		t.Fatalf("merge without an explicit method = %+v, %v", pr, err)
	}
}

func TestRebaseReplayConflictLeavesTargetUntouched(t *testing.T) {
	f := newMergeFixture(t, false, false)
	f.input.Method = MergeMethodRebase
	f.store.methods = AllowedMergeMethods{Rebase: true}
	// The merge tree is clean because the last change reverts the conflicting
	// commit. Replaying it in order still conflicts after the first pick.
	tree := f.git.git(t, f.git.headPath, "", "rev-parse", f.git.head+"^{tree}")
	conflict := commitFixture(t, f.git.binary, f.git.headPath, "feature", "conflicting work\n", f.git.head)
	f.git.head = f.git.git(t, f.git.headPath, "", "commit-tree", tree, "-p", conflict, "-m", "revert conflict")
	f.git.git(t, f.git.headPath, "", "update-ref", "refs/heads/feature", f.git.head)
	f.store.pr.ResolvedHeadOID = f.git.head
	f.git.git(t, f.git.basePath, "", "merge-tree", "--write-tree", f.git.base, f.git.head)
	f.assertMergeConflict(t)
}

func (f mergeFixture) assertMergeConflict(t *testing.T) {
	t.Helper()
	refs := f.git.git(t, f.git.basePath, "", "for-each-ref")
	_, err := f.service.Merge(context.Background(), f.input)
	var conflict *platformgit.MergeConflictError
	if !errors.Is(err, ErrMergeConflict) || !errors.As(err, &conflict) || !slices.Equal(conflict.Paths, []string{"file.txt"}) {
		t.Fatalf("merge conflict = %v, paths = %+v", err, conflict)
	}
	f.assertUnpublished(t, f.git.base)
	if got := f.git.git(t, f.git.basePath, "", "for-each-ref"); got != refs {
		t.Fatalf("refs changed from %q to %q", refs, got)
	}
	for _, name := range []string{"index", "MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "sequencer", "rebase-merge", "rebase-apply"} {
		if _, err := os.Stat(filepath.Join(f.git.basePath, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("unexpected operation state %s: stat = %v", name, err)
		}
	}
}

func (f *mergeGitFixture) appendHeadCommit(t *testing.T) string {
	t.Helper()
	blob := f.git(t, f.headPath, "second change\n", "hash-object", "-w", "--stdin")
	files := f.git(t, f.headPath, "", "ls-tree", f.head)
	tree := f.git(t, f.headPath, files+"\n100644 blob "+blob+"\tsecond.txt\n", "mktree")
	oid := f.gitWithEnv(t, f.headPath, "Second change\n\nPreserve this body.\n", map[string]string{
		"GIT_AUTHOR_NAME": "Second Author", "GIT_AUTHOR_EMAIL": "second@example.com",
		"GIT_AUTHOR_DATE": "2004-05-06T07:08:09-06:30",
	}, "commit-tree", tree, "-p", f.head)
	f.git(t, f.headPath, "", "update-ref", "refs/heads/feature", oid)
	f.head = oid
	return oid
}

func (f mergeGitFixture) assertLinearMerge(t *testing.T, pr PullRequest, input MergeInput, sources []string) {
	t.Helper()
	if pr.State != StateMerged || pr.MergeMethod != input.Method || pr.MergeCommitOID == "" ||
		pr.MergedAt == nil || pr.MergedBy != input.Actor.UserID {
		t.Fatalf("merged pull request = %+v", pr)
	}
	f.assertTarget(t, pr.MergeCommitOID)
	wantTree := f.git(t, f.basePath, "", "merge-tree", "--write-tree", f.base, f.head)
	if got := f.git(t, f.basePath, "", "rev-parse", pr.MergeCommitOID+"^{tree}"); got != wantTree {
		t.Fatalf("merged tree = %s, want %s", got, wantTree)
	}
	revs := strings.Fields(f.git(t, f.basePath, "", "rev-list", "--reverse", f.base+".."+pr.MergeCommitOID))
	if input.Method == MergeMethodSquash {
		if !slices.Equal(revs, []string{pr.MergeCommitOID}) || len(pr.ReplayedCommitOIDs) != 0 {
			t.Fatalf("squash commits = %v, merge result = %+v", revs, pr)
		}
		want := fmt.Sprintf("%s\n%s <%s>\n%s <%s>\n%d %d\n%s (#%d)", f.base,
			input.Author.Name, input.Author.Email, input.Committer.Name, input.Committer.Email,
			pr.MergedAt.Unix(), pr.MergedAt.Unix(), pr.Title, pr.Number)
		if got := f.git(t, f.basePath, "", "show", "-s", "--format=%P%n%an <%ae>%n%cn <%ce>%n%at %ct%n%s", pr.MergeCommitOID); got != want {
			t.Fatalf("squash metadata = %q, want %q", got, want)
		}
		return
	}
	if len(revs) != len(sources) || !slices.Equal(revs, pr.ReplayedCommitOIDs) {
		t.Fatalf("rebase commits = %v, merge result = %+v", revs, pr)
	}
	parent := f.base
	for i, oid := range revs {
		const authorFormat = "--format=%an <%ae>%n%ai%n%B"
		want := f.git(t, f.basePath, "", "show", "-s", authorFormat, sources[i])
		if got := f.git(t, f.basePath, "", "show", "-s", authorFormat, oid); got != want {
			t.Fatalf("replay author and message = %q, want %q", got, want)
		}
		want = fmt.Sprintf("%s\n%s <%s>\n%d", parent, input.Committer.Name, input.Committer.Email, pr.MergedAt.Unix())
		if got := f.git(t, f.basePath, "", "show", "-s", "--format=%P%n%cn <%ce>%n%ct", oid); got != want {
			t.Fatalf("replay parent and committer = %q, want %q", got, want)
		}
		parent = oid
	}
}
