package pullrequest

import (
	"context"
	"errors"
	"testing"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

func TestAnchorMatchesComparisonUsesLineContentAndKeepsUntouchedContext(t *testing.T) {
	oldPatch := "@@ -1,3 +1,3 @@\n context\n-base line\n+old line\n untouched\n"
	newPatch := "@@ -1,3 +1,3 @@\n context\n-base line\n+new line\n untouched\n"
	oldFile := platformgit.DiffFile{Path: "src/file.go", OldPath: "src/file.go", Patch: oldPatch}
	newFile := platformgit.DiffFile{Path: "src/file.go", OldPath: "src/file.go", Patch: newPatch}
	oldComparison := Comparison{BaseOID: "base-1", HeadOID: "head-1", Files: []platformgit.DiffFile{oldFile}}
	changed := ReviewThread{Anchor: ReviewAnchor{FilePath: "src/file.go", Side: DiffSideRight, Line: 2}}
	changed.AnchorFingerprint = comparisonAnchorFingerprint(oldComparison, changed.Anchor)
	untouched := ReviewThread{Anchor: ReviewAnchor{FilePath: "src/file.go", Side: DiffSideRight, Line: 3}}
	untouched.AnchorFingerprint = comparisonAnchorFingerprint(oldComparison, untouched.Anchor)
	current := Comparison{BaseOID: "base-1", HeadOID: "head-2", Files: []platformgit.DiffFile{newFile}}
	if changed.AnchorFingerprint == "" || untouched.AnchorFingerprint == "" {
		t.Fatal("original line evidence was not captured")
	}
	if anchorMatchesComparison(changed.Anchor, changed.AnchorFingerprint, current) {
		t.Fatal("a changed line remained current")
	}
	if !anchorMatchesComparison(untouched.Anchor, untouched.AnchorFingerprint, current) {
		t.Fatal("an untouched line became outdated")
	}
	if anchorMatchesComparison(untouched.Anchor, "", current) {
		t.Fatal("a thread without line evidence remained current")
	}
	if anchorMatchesComparison(changed.Anchor, changed.AnchorFingerprint, Comparison{
		BaseOID: "base-1", HeadOID: "head-3", Files: []platformgit.DiffFile{{Path: "other.go", OldPath: "other.go", Patch: newPatch}},
	}) {
		t.Fatal("an anchor with no correspondence remained current")
	}
}

func TestAnchorMatchesComparisonRejectsRepeatedLineAfterShift(t *testing.T) {
	anchor := ReviewAnchor{FilePath: "file.go", Side: DiffSideRight, Line: 2}
	old := Comparison{Files: []platformgit.DiffFile{{
		Path: "file.go", OldPath: "file.go", Patch: "@@ -1 +1,3 @@\n context\n+repeat\n+repeat\n",
	}}}
	current := Comparison{Files: []platformgit.DiffFile{{
		Path: "file.go", OldPath: "file.go", Patch: "@@ -1 +1,2 @@\n context\n+repeat\n",
	}}}
	fingerprint := comparisonAnchorFingerprint(old, anchor)
	if !anchorMatchesComparison(anchor, fingerprint, old) {
		t.Fatal("the identical file patch lost its original anchor")
	}
	if anchorMatchesComparison(anchor, fingerprint, current) {
		t.Fatal("a same-number occurrence of a repeated line remained current")
	}
}

func TestComparisonPatchFingerprintChangesWithSnapshot(t *testing.T) {
	first := Comparison{BaseOID: "base-1", HeadOID: "head-1", Files: []platformgit.DiffFile{{
		Path: "file.go", OldPath: "file.go", Patch: "@@ -1 +1 @@\n-old\n+new\n",
	}}}
	second := first
	second.HeadOID = "head-2"
	if comparisonPatchFingerprint(first) == comparisonPatchFingerprint(second) {
		t.Fatal("different head revisions share a patch fingerprint")
	}
	second.HeadOID = first.HeadOID
	second.Files = []platformgit.DiffFile{{Path: "file.go", OldPath: "file.go", Patch: "@@ -1 +1 @@\n-old\n+other\n"}}
	if comparisonPatchFingerprint(first) == comparisonPatchFingerprint(second) {
		t.Fatal("different patch content shares a patch fingerprint")
	}
}

type diffHistoryStore struct {
	*lifecycleStoreFake
	version DiffVersion
}

func (s *diffHistoryStore) ListDiffVersions(_ context.Context, pullRequestID string) ([]DiffVersion, error) {
	if s.version.PullRequestID != pullRequestID {
		return nil, nil
	}
	return []DiffVersion{s.version}, nil
}

func (s *diffHistoryStore) GetDiffVersion(_ context.Context, id string) (DiffVersion, error) {
	if s.version.ID != id {
		return DiffVersion{}, ErrNotFound
	}
	return s.version, nil
}

type diffHistoryRunner struct {
	requests []platformgit.DiffRequest
}

func (r *diffHistoryRunner) Diff(_ context.Context, request platformgit.DiffRequest) (platformgit.DiffResult, error) {
	r.requests = append(r.requests, request)
	return platformgit.DiffResult{}, nil
}

func (r *diffHistoryRunner) DiffFile(_ context.Context, request platformgit.DiffRequest, path string) (platformgit.DiffFile, error) {
	r.requests = append(r.requests, request)
	return platformgit.DiffFile{Path: path, Patch: "@@ -1 +1 @@\n-before\n+reviewed\n"}, nil
}

func TestHistoricalDiffUsesRecordedRevisionsAndChecksRepositoryAccess(t *testing.T) {
	ctx := context.Background()
	baseID, headID := uuid.NewString(), uuid.NewString()
	pr := PullRequest{
		ID: uuid.NewString(), Number: 1, RepositoryID: baseID, HeadRepositoryID: headID,
		ResolvedBaseOID: "cccccccccccccccccccccccccccccccccccccccc", ResolvedHeadOID: "dddddddddddddddddddddddddddddddddddddddd",
		DiffVersionID: uuid.NewString(),
	}
	version := DiffVersion{
		ID: uuid.NewString(), PullRequestID: pr.ID, PatchFingerprint: "original-patch",
		BaseOID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadOID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	store := &diffHistoryStore{lifecycleStoreFake: newLifecycleStoreFake(), version: version}
	store.rows[pr.Number] = pr
	access := &lifecycleAccessFake{levels: map[string]repository.Level{baseID: repository.LevelRead, headID: repository.LevelRead}}
	root := t.TempDir()
	layout, err := storage.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	runner := &diffHistoryRunner{}
	diffs := NewDiffService(access, store, runner, layout)
	lifecycle := NewLifecycleService(access, store, nil)
	input := GetInput{Actor: repository.User(testUserID, false), RepositoryID: baseID, Number: pr.Number}
	fileInput := DiffFileInput{GetInput: input, VersionID: version.ID, Path: "file.go"}
	versionInput := GetDiffVersionInput{GetInput: input, VersionID: version.ID}
	page, err := diffs.Page(ctx, DiffPageInput{GetInput: input, VersionID: version.ID})
	if err != nil || page.Revision.ID != version.ID || page.Revision.PatchFingerprint != version.PatchFingerprint {
		t.Fatalf("historical diff page = %+v, %v", page, err)
	}
	file, err := diffs.File(ctx, fileInput)
	if err != nil || file.Path != fileInput.Path || file.Patch == "" || len(runner.requests) != 2 {
		t.Fatalf("historical file = %+v, %v, requests = %+v", file, err, runner.requests)
	}
	for _, request := range runner.requests {
		if request.Base != version.BaseOID || request.Head != version.HeadOID {
			t.Fatalf("historical request uses revisions %s and %s", request.Base, request.Head)
		}
	}
	versions, err := lifecycle.ListDiffVersions(ctx, input)
	if err != nil || len(versions) != 1 || versions[0] != version {
		t.Fatalf("diff history = %+v, %v", versions, err)
	}
	if got, err := lifecycle.GetDiffVersion(ctx, versionInput); err != nil || got != version {
		t.Fatalf("historical version = %+v, %v", got, err)
	}
	delete(access.levels, headID)
	if _, err := lifecycle.ListDiffVersions(ctx, input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("inaccessible fork history = %v", err)
	}
	if _, err := lifecycle.GetDiffVersion(ctx, versionInput); !errors.Is(err, ErrNotFound) {
		t.Fatalf("inaccessible fork version = %v", err)
	}
	if _, err := diffs.File(ctx, fileInput); !errors.Is(err, ErrNotFound) {
		t.Fatalf("inaccessible fork patch = %v", err)
	}
	access.levels[headID] = repository.LevelRead
	store.version.PullRequestID = uuid.NewString()
	if _, err := lifecycle.GetDiffVersion(ctx, versionInput); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another pull request's version = %v", err)
	}
	if _, err := diffs.File(ctx, fileInput); !errors.Is(err, ErrNotFound) || len(runner.requests) != 2 {
		t.Fatalf("another pull request's patch = %v, requests = %+v", err, runner.requests)
	}
}
