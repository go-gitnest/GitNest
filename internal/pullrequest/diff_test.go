package pullrequest

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/repository"
)

func TestDiffServicePagesAndLoadsLargeComparison(t *testing.T) {
	const totalFiles = 2048
	const lazyPath = "change-0002.txt"
	lazyLines := platformgit.DefaultDiffLazyThresholdLines + 1
	service, store, input := newDiffServiceFixture(t, totalFiles, lazyLines)
	ctx := t.Context()
	pr := store.rows[input.Number]
	revision := DiffRevision{BaseOID: pr.ResolvedBaseOID, HeadOID: pr.ResolvedHeadOID}

	first, err := service.Page(ctx, DiffPageInput{GetInput: input, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	assertDiffPageFiles(t, first, totalFiles, "change-0000.txt", "change-0001.txt")
	if !first.Truncated || first.TruncationReason != "file_count" || first.Revision != revision ||
		first.Next == nil || *first.Next != (DiffCursor{Offset: 2, Revision: revision}) {
		t.Fatalf("first page truncation = (%t, %q), revision = %+v, next = %+v", first.Truncated, first.TruncationReason, first.Revision, first.Next)
	}

	second, err := service.Page(ctx, DiffPageInput{GetInput: input, After: first.Next, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	assertDiffPageFiles(t, second, totalFiles, lazyPath, "change-0003.txt")
	if !second.Truncated || second.TruncationReason != "lazy_threshold" ||
		second.Next == nil || *second.Next != (DiffCursor{Offset: 4, Revision: revision}) {
		t.Fatalf("second page truncation = (%t, %q), next = %+v", second.Truncated, second.TruncationReason, second.Next)
	}
	deferred := second.Files[0]
	if !deferred.Truncated || !deferred.PatchDeferred || deferred.TruncationReason != "lazy_threshold" ||
		deferred.Patch != "" || deferred.PatchBytes != 0 {
		t.Fatalf("deferred file truncation = (%t, %q), deferred = %t, patch bytes = %d/%d", deferred.Truncated, deferred.TruncationReason, deferred.PatchDeferred, len(deferred.Patch), deferred.PatchBytes)
	}

	fileInput := DiffFileInput{GetInput: input, Path: lazyPath, Revision: &second.Revision}
	file, err := service.File(ctx, fileInput)
	if err != nil {
		t.Fatal(err)
	}
	if file.Path != lazyPath || file.Truncated || file.PatchDeferred || file.PatchBytes != int64(len(file.Patch)) ||
		!strings.Contains(file.Patch, "\n+++ b/"+lazyPath+"\n") ||
		strings.Count(file.Patch, "+lazy payload\n") != lazyLines || file.Additions != lazyLines || file.Deletions != 0 {
		t.Fatalf("loaded file path = %q, truncation = (%t, %q), deferred = %t, patch bytes = %d/%d, additions = %d, deletions = %d", file.Path, file.Truncated, file.TruncationReason, file.PatchDeferred, len(file.Patch), file.PatchBytes, file.Additions, file.Deletions)
	}
	missing, err := service.File(ctx, DiffFileInput{GetInput: input, Path: "absent.txt"})
	if err != ErrNotFound || missing != (platformgit.DiffFile{}) {
		t.Fatalf("unknown file = %+v, %v, want empty file and ErrNotFound", missing, err)
	}

	invalidCursor := DiffCursor{Revision: revision}
	invalid, err := service.Page(ctx, DiffPageInput{GetInput: input, After: &invalidCursor})
	if !errors.Is(err, ErrInvalidDiffCursor) || !reflect.DeepEqual(invalid, DiffPage{}) {
		t.Fatalf("invalid cursor returned %d files, %v, want empty page and ErrInvalidDiffCursor", invalid.ReturnedFiles, err)
	}

	pr.ResolvedHeadOID = pr.ResolvedBaseOID
	store.rows[input.Number] = pr
	stale, err := service.Page(ctx, DiffPageInput{GetInput: input, After: first.Next, Limit: 2})
	if !errors.Is(err, ErrConflict) || !reflect.DeepEqual(stale, DiffPage{}) {
		t.Fatalf("stale cursor returned %d files, %v, want empty page and ErrConflict", stale.ReturnedFiles, err)
	}
	file, err = service.File(ctx, fileInput)
	if !errors.Is(err, ErrConflict) || file != (platformgit.DiffFile{}) {
		t.Fatalf("stale file request returned path %q, %v, want empty file and ErrConflict", file.Path, err)
	}
}

func TestDiffServiceDeniesRepositoryReads(t *testing.T) {
	service, _, input := newDiffServiceFixture(t, 1, 0)
	input.Actor = repository.User("outsider", false)

	page, err := service.Page(t.Context(), DiffPageInput{GetInput: input})
	if err != ErrNotFound || !reflect.DeepEqual(page, DiffPage{}) {
		t.Fatalf("denied page = %+v, %v, want empty page and ErrNotFound", page, err)
	}
	file, err := service.File(t.Context(), DiffFileInput{GetInput: input, Path: "change-0000.txt"})
	if err != ErrNotFound || file != (platformgit.DiffFile{}) {
		t.Fatalf("denied file = %+v, %v, want empty file and ErrNotFound", file, err)
	}
}

func assertDiffPageFiles(t *testing.T, page DiffPage, total int, paths ...string) {
	t.Helper()
	if page.TotalFiles == nil {
		t.Fatalf("total files is unknown, want %d", total)
	}
	if *page.TotalFiles != total {
		t.Fatalf("total files = %d, want %d", *page.TotalFiles, total)
	}
	if page.ReturnedFiles != len(paths) || len(page.Files) != len(paths) {
		t.Fatalf("returned files = %d, file entries = %d, want %d", page.ReturnedFiles, len(page.Files), len(paths))
	}
	for i, path := range paths {
		if page.Files[i].Path != path {
			t.Fatalf("file %d = %q, want %q", i, page.Files[i].Path, path)
		}
	}
}

func newDiffServiceFixture(t *testing.T, fileCount, lazyLines int) (*DiffService, *lifecycleStoreFake, GetInput) {
	t.Helper()
	gitPath := testGitBinary(t)
	root := t.TempDir()
	layout, err := storage.NewLayout(filepath.Join(root, "repositories"), filepath.Join(root, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	const storageID = "01920000-0000-7000-8000-000000000083"
	path, err := layout.EnsureRepository(storageID)
	if err != nil {
		t.Fatal(err)
	}
	initBareRepository(t, gitPath, path)
	base := commitFixture(t, gitPath, path, "main", "base\n", "")
	baseBlob := diffFixtureGit(t, gitPath, path, "base\n", "hash-object", "--stdin")
	smallBlob := diffFixtureGit(t, gitPath, path, "small payload\n", "hash-object", "-w", "--stdin")
	largeBlob := smallBlob
	if lazyLines > 0 {
		largeBlob = diffFixtureGit(t, gitPath, path, strings.Repeat("lazy payload\n", lazyLines), "hash-object", "-w", "--stdin")
	}
	var entries strings.Builder
	fmt.Fprintf(&entries, "100644 blob %s\tfile.txt\n", baseBlob)
	for i := range fileCount {
		blob := smallBlob
		if i == 2 {
			blob = largeBlob
		}
		fmt.Fprintf(&entries, "100644 blob %s\tchange-%04d.txt\n", blob, i)
	}
	tree := diffFixtureGit(t, gitPath, path, entries.String(), "mktree")
	head := diffFixtureGit(t, gitPath, path, "", "commit-tree", tree, "-p", base, "-m", "large comparison")
	runner, err := platformgit.NewRunner(gitPath, layout, 2)
	if err != nil {
		t.Fatal(err)
	}
	input := GetInput{Actor: repository.User("reader", false), RepositoryID: testRepoID, Number: 1}
	store := newLifecycleStoreFake()
	store.rows[input.Number] = PullRequest{
		RepositoryID: input.RepositoryID, Number: input.Number, HeadRepositoryID: input.RepositoryID,
		ResolvedBaseOID: base, ResolvedHeadOID: head,
	}
	access := diffFixtureAccess{reader: input.Actor, repo: repository.Repository{ID: input.RepositoryID, StorageID: storageID}}
	return NewDiffService(access, store, runner, layout), store, input
}

func diffFixtureGit(t *testing.T, gitPath, path, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command(gitPath, append([]string{"-C", path}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", args[0], err, output)
	}
	return strings.TrimSpace(string(output))
}

type diffFixtureAccess struct {
	reader repository.Principal
	repo   repository.Repository
}

func (a diffFixtureAccess) Require(_ context.Context, actor repository.Principal, id string, level repository.Level) (repository.Repository, repository.Level, error) {
	if actor != a.reader || id != a.repo.ID {
		return repository.Repository{}, repository.LevelNone, repository.ErrNotFound
	}
	if !repository.LevelRead.Allows(level) {
		return repository.Repository{}, repository.LevelRead, repository.ErrForbidden
	}
	return a.repo, repository.LevelRead, nil
}
