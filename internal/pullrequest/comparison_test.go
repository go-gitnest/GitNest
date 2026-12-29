package pullrequest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type comparisonAccessFake struct {
	repositories map[string]repository.Repository
	denied       map[string]bool
}

type comparisonStoreFake struct {
	mu   sync.Mutex
	rows []Comparison
}

func (s *comparisonStoreFake) SaveComparison(_ context.Context, comparison Comparison) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = append(s.rows, comparison)
	return nil
}

func (s *comparisonStoreFake) Comparisons() []Comparison {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := make([]Comparison, len(s.rows))
	copy(rows, s.rows)
	return rows
}

func (f comparisonAccessFake) Require(_ context.Context, _ repository.Principal, id string, _ repository.Level) (repository.Repository, repository.Level, error) {
	if f.denied[id] {
		return repository.Repository{}, repository.LevelNone, repository.ErrNotFound
	}
	row, ok := f.repositories[id]
	if !ok {
		return repository.Repository{}, repository.LevelNone, repository.ErrNotFound
	}
	return row, repository.LevelRead, nil
}

func TestCompareResolvesBranchesAndPersistsOnlyAfterSuccess(t *testing.T) {
	gitPath := testGitBinary(t)
	root := t.TempDir()
	layout, err := storage.NewLayout(filepath.Join(root, "repositories"), filepath.Join(root, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	baseStorage := "01920000-0000-7000-8000-000000000080"
	basePath, err := layout.EnsureRepository(baseStorage)
	if err != nil {
		t.Fatal(err)
	}
	initBareRepository(t, gitPath, basePath)
	base := commitFixture(t, gitPath, basePath, "main", "base\n", "")
	commitFixture(t, gitPath, basePath, "feature", "head\n", base)
	if err := exec.Command(gitPath, "-C", basePath, "update-ref", "refs/tags/v1", base).Run(); err != nil {
		t.Fatal(err)
	}

	store := &comparisonStoreFake{}
	access := comparisonAccessFake{repositories: map[string]repository.Repository{
		"base": {ID: "base", StorageID: baseStorage},
	}}
	runner, err := platformgit.NewRunner(gitPath, layout, 2)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(access, runner, layout, store)
	comparison, err := service.Compare(context.Background(), CompareInput{
		Actor:         repository.User("actor", false),
		RepositoryID:  "base",
		BaseRef:       "main",
		HeadRef:       "feature",
		PullRequestID: "pr-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if comparison.BaseOID != base || comparison.HeadOID == "" || comparison.MergeBase != base || comparison.CommitCount != 1 {
		t.Fatalf("comparison = %+v", comparison)
	}
	if got := revParseRef(t, gitPath, basePath, "main"); got != comparison.BaseOID {
		t.Fatalf("base OID = %q, git rev-parse = %q", comparison.BaseOID, got)
	}
	if got := revParseRef(t, gitPath, basePath, "feature"); got != comparison.HeadOID {
		t.Fatalf("head OID = %q, git rev-parse = %q", comparison.HeadOID, got)
	}
	if len(store.Comparisons()) != 1 || len(comparison.Files) != 1 {
		t.Fatalf("stored comparison = %+v", comparison)
	}

	missing, err := service.Compare(context.Background(), CompareInput{
		Actor: repository.User("actor", false), RepositoryID: "base", BaseRef: "main", HeadRef: "gone",
	})
	if !errors.Is(err, ErrRefNotFound) || !errors.Is(err, ErrNotFound) || missing.BaseOID != "" || missing.HeadOID != "" {
		t.Fatalf("missing branch = %+v, %v", missing, err)
	}
	if len(store.Comparisons()) != 1 {
		t.Fatalf("missing branch created a row: %d", len(store.Comparisons()))
	}

	if _, err := service.Compare(context.Background(), CompareInput{
		Actor: repository.User("actor", false), RepositoryID: "base", BaseRef: "refs/tags/v1", HeadRef: "feature",
	}); !errors.Is(err, ErrBranchOnly) {
		t.Fatalf("tag ref = %v, want ErrBranchOnly", err)
	}
}

func TestCompareInaccessibleForkIsNotFoundAndAllowedForkUsesAlternates(t *testing.T) {
	gitPath := testGitBinary(t)
	root := t.TempDir()
	layout, err := storage.NewLayout(filepath.Join(root, "repositories"), filepath.Join(root, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	baseStorage := "01920000-0000-7000-8000-000000000081"
	forkStorage := "01920000-0000-7000-8000-000000000082"
	basePath, err := layout.EnsureRepository(baseStorage)
	if err != nil {
		t.Fatal(err)
	}
	initBareRepository(t, gitPath, basePath)
	base := commitFixture(t, gitPath, basePath, "main", "base\n", "")
	if err := layout.CopyRepository(context.Background(), baseStorage, forkStorage); err != nil {
		t.Fatal(err)
	}
	forkPath, err := layout.RepositoryPath(forkStorage)
	if err != nil {
		t.Fatal(err)
	}
	commitFixture(t, gitPath, forkPath, "feature", "fork\n", base)

	access := comparisonAccessFake{repositories: map[string]repository.Repository{
		"base": {ID: "base", StorageID: baseStorage},
		"fork": {ID: "fork", StorageID: forkStorage},
	}, denied: map[string]bool{"private-fork": true}}
	runner, err := platformgit.NewRunner(gitPath, layout, 2)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(access, runner, layout)
	if _, err := service.Compare(context.Background(), CompareInput{
		Actor: repository.User("actor", false), RepositoryID: "base", HeadRepositoryID: "private-fork", BaseRef: "main", HeadRef: "feature",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("inaccessible fork = %v, want ErrNotFound", err)
	}
	comparison, err := service.Compare(context.Background(), CompareInput{
		Actor: repository.User("actor", false), RepositoryID: "base", HeadRepositoryID: "fork", BaseRef: "main", HeadRef: "feature",
	})
	if err != nil {
		t.Fatal(err)
	}
	if comparison.HeadRepositoryID != "fork" || comparison.BaseOID != base || comparison.CommitCount != 1 {
		t.Fatalf("fork comparison = %+v", comparison)
	}
}

func testGitBinary(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath(strings.TrimSpace(os.Getenv("GITNEST_TEST_GIT_BIN")))
	if strings.TrimSpace(os.Getenv("GITNEST_TEST_GIT_BIN")) == "" {
		path, err = exec.LookPath("git")
	}
	if err != nil {
		t.Skipf("git is required for comparison fixtures: %v", err)
	}
	return path
}

func initBareRepository(t *testing.T, gitPath, path string) {
	t.Helper()
	if output, err := exec.Command(gitPath, "init", "--bare", "--quiet", "--initial-branch=main", path).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, output)
	}
}

func commitFixture(t *testing.T, gitPath, path, branch, content, parent string) string {
	t.Helper()
	blobCommand := exec.Command(gitPath, "-C", path, "hash-object", "-w", "--stdin")
	blobCommand.Stdin = strings.NewReader(content)
	blob, err := blobCommand.Output()
	if err != nil {
		t.Fatal(err)
	}
	treeCommand := exec.Command(gitPath, "-C", path, "mktree")
	treeCommand.Stdin = strings.NewReader("100644 blob " + strings.TrimSpace(string(blob)) + "\tfile.txt\n")
	tree, err := treeCommand.Output()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-C", path, "commit-tree", strings.TrimSpace(string(tree)), "-m", branch}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	commitCommand := exec.Command(gitPath, args...)
	commitCommand.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
	commit, err := commitCommand.Output()
	if err != nil {
		t.Fatal(err)
	}
	oid := strings.TrimSpace(string(commit))
	if output, err := exec.Command(gitPath, "-C", path, "update-ref", "refs/heads/"+branch, oid).CombinedOutput(); err != nil {
		t.Fatalf("update-ref: %v\n%s", err, output)
	}
	return oid
}

func revParseRef(t *testing.T, gitPath, path, branch string) string {
	t.Helper()
	output, err := exec.Command(gitPath, "-C", path, "rev-parse", "refs/heads/"+branch).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(output))
}
