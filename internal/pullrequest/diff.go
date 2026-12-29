package pullrequest

import (
	"context"
	"errors"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// DiffStore reads the comparison snapshot stored by the pull-request lifecycle.
type DiffStore interface {
	Get(context.Context, string, int64) (PullRequest, error)
}

// PagedDiffRunner provides the bounded Git operations used by DiffService.
type PagedDiffRunner interface {
	Diff(context.Context, platformgit.DiffRequest) (platformgit.DiffResult, error)
	DiffFile(context.Context, platformgit.DiffRequest, string) (platformgit.DiffFile, error)
}

var ErrInvalidDiffCursor = errors.New("diff continuation offset must be positive")

// DiffService serves bounded patches from a pull request's recorded revisions.
type DiffService struct {
	access AccessService
	store  DiffStore
	runner PagedDiffRunner
	layout *storage.Layout
}

func NewDiffService(access AccessService, store DiffStore, runner PagedDiffRunner, layout *storage.Layout) *DiffService {
	return &DiffService{access: access, store: store, runner: runner, layout: layout}
}

// DiffRevision identifies the stored base-to-head comparison used for the page.
type DiffRevision struct {
	ID               string `json:"id,omitempty"`
	BaseOID          string `json:"base_oid"`
	HeadOID          string `json:"head_oid"`
	PatchFingerprint string `json:"patch_fingerprint,omitempty"`
}

func currentDiffRevision(pr PullRequest) DiffRevision {
	return DiffRevision{ID: pr.DiffVersionID, BaseOID: pr.ResolvedBaseOID, HeadOID: pr.ResolvedHeadOID,
		PatchFingerprint: pr.CurrentDiffVersion.PatchFingerprint}
}

func (revision DiffRevision) matches(expected DiffRevision) bool {
	return revision.BaseOID == expected.BaseOID && revision.HeadOID == expected.HeadOID &&
		(expected.ID == "" || revision.ID == expected.ID) &&
		(expected.PatchFingerprint == "" || revision.PatchFingerprint == expected.PatchFingerprint)
}

// DiffCursor resumes at Offset in the changed-file order for Revision.
type DiffCursor struct {
	Offset   int          `json:"offset"`
	Revision DiffRevision `json:"revision"`
}

type DiffPageInput struct {
	GetInput
	// VersionID selects a historical snapshot when supplied.
	VersionID string
	// After is nil for the first page. A continuation uses the previous page's Next.
	After *DiffCursor
	// Limit may request a smaller page than the Git diff file cap.
	Limit int
}

type DiffFileInput struct {
	GetInput
	// VersionID selects the snapshot that contains the original file patch.
	VersionID string
	// Path is the file's Path in the diff, including the destination for a rename.
	Path string
	// Revision, when supplied, rejects a file request for a superseded comparison.
	Revision *DiffRevision
}

// DiffPage is the shared web/API diff payload. TotalFiles is the exact count
// across all pages, or null if Git could only inspect part of the metadata.
// ReturnedFiles counts this response's entries, including entries without a
// patch. Truncated is true whenever files or patches are absent from the
// response. Next is present when the metadata scan found more files.
//
// A file with Truncated set has no patch. PatchDeferred identifies patches
// beyond the inline threshold. Use File with the file's Path and this Revision
// to request a complete patch subject to the hard file and request limits.
type DiffPage struct {
	Files            []platformgit.DiffFile `json:"files"`
	TotalFiles       *int                   `json:"total_files"`
	ReturnedFiles    int                    `json:"returned_files"`
	Truncated        bool                   `json:"truncated"`
	TruncationReason string                 `json:"truncation_reason,omitempty"`
	PatchBytes       int64                  `json:"patch_bytes"`
	Revision         DiffRevision           `json:"revision"`
	Next             *DiffCursor            `json:"next,omitempty"`
}

// Page returns a window of file metadata and the patches that fit inline.
func (s *DiffService) Page(ctx context.Context, input DiffPageInput) (DiffPage, error) {
	request, revision, err := s.authorizedRequest(ctx, input.GetInput, input.VersionID)
	if err != nil {
		return DiffPage{}, err
	}
	if input.After != nil {
		if !revision.matches(input.After.Revision) {
			return DiffPage{}, ErrConflict
		}
		if input.After.Offset < 1 {
			return DiffPage{}, ErrInvalidDiffCursor
		}
		request.Offset = input.After.Offset
	}
	if input.Limit > 0 {
		request.Limits.MaxFiles = min(input.Limit, request.Limits.MaxFiles)
	}
	request.DeferLargePatches = true

	diff, err := s.runner.Diff(ctx, request)
	if err != nil {
		return DiffPage{}, diffReadError(err)
	}
	page := DiffPage{
		Files: diff.Files, TotalFiles: diff.TotalFiles, ReturnedFiles: diff.FileCount,
		Truncated: diff.Truncated, TruncationReason: diff.TruncationReason,
		PatchBytes: diff.TotalBytes, Revision: revision,
	}
	if diff.NextOffset != nil {
		page.Next = &DiffCursor{Offset: *diff.NextOffset, Revision: revision}
	}
	return page, nil
}

// File returns a single changed file using the same metadata as Page. It can
// load paths outside the first page and patches deferred by the inline limit.
func (s *DiffService) File(ctx context.Context, input DiffFileInput) (platformgit.DiffFile, error) {
	request, revision, err := s.authorizedRequest(ctx, input.GetInput, input.VersionID)
	if err != nil {
		return platformgit.DiffFile{}, err
	}
	if input.Revision != nil && !revision.matches(*input.Revision) {
		return platformgit.DiffFile{}, ErrConflict
	}
	file, err := s.runner.DiffFile(ctx, request, input.Path)
	return file, diffReadError(err)
}

func (s *DiffService) authorizedRequest(ctx context.Context, input GetInput, versionID string) (platformgit.DiffRequest, DiffRevision, error) {
	if s == nil || s.access == nil || s.store == nil || s.layout == nil || s.runner == nil {
		return platformgit.DiffRequest{}, DiffRevision{}, ErrComparisonUnavailable
	}
	base, _, err := s.access.Require(ctx, input.Actor, input.RepositoryID, repository.LevelRead)
	if err != nil {
		return platformgit.DiffRequest{}, DiffRevision{}, mapAccessError(err)
	}
	pr, err := s.store.Get(ctx, input.RepositoryID, input.Number)
	if err != nil {
		return platformgit.DiffRequest{}, DiffRevision{}, err
	}
	head := base
	if pr.HeadRepositoryID != input.RepositoryID {
		head, _, err = s.access.Require(ctx, input.Actor, pr.HeadRepositoryID, repository.LevelRead)
		if err != nil {
			return platformgit.DiffRequest{}, DiffRevision{}, mapAccessError(err)
		}
	}
	basePath, err := s.layout.RepositoryPath(base.StorageID)
	if err != nil {
		return platformgit.DiffRequest{}, DiffRevision{}, ErrComparisonUnavailable
	}
	headPath, err := s.layout.RepositoryPath(head.StorageID)
	if err != nil {
		return platformgit.DiffRequest{}, DiffRevision{}, ErrComparisonUnavailable
	}
	revision := currentDiffRevision(pr)
	if versionID != "" && versionID != pr.DiffVersionID {
		store, ok := s.store.(DiffVersionStore)
		if !ok {
			return platformgit.DiffRequest{}, DiffRevision{}, ErrNotFound
		}
		version, err := diffVersionForPullRequest(ctx, store, pr.ID, versionID)
		if err != nil {
			return platformgit.DiffRequest{}, DiffRevision{}, err
		}
		revision = DiffRevision{ID: version.ID, BaseOID: version.BaseOID, HeadOID: version.HeadOID,
			PatchFingerprint: version.PatchFingerprint}
	}
	if !validObjectID(revision.BaseOID) || !validObjectID(revision.HeadOID) {
		return platformgit.DiffRequest{}, DiffRevision{}, ErrComparisonUnavailable
	}
	return platformgit.DiffRequest{
		RepositoryPath: headPath, Base: revision.BaseOID, Head: revision.HeadOID,
		AlternateObjectDirectories: comparisonAlternates(basePath, headPath),
		Limits:                     platformgit.DefaultDiffLimits(),
	}, revision, nil
}

func diffReadError(err error) error {
	switch {
	case err == nil, errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, platformgit.ErrDiffFileNotFound):
		return ErrNotFound
	default:
		return ErrComparisonUnavailable
	}
}
