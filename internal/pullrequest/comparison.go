// Package pullrequest contains pull-request comparison rules. It resolves
// repository access and branch refs before any comparison is persisted, so an
// inaccessible fork is indistinguishable from a missing repository or ref.
package pullrequest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/repository"
)

var (
	// ErrNotFound is returned for a repository or fork the actor cannot read.
	// It intentionally carries no repository or ref name.
	ErrNotFound = errors.New("pull-request comparison not found")
	// ErrRefNotFound reports a branch that is absent, deleted, or does not point
	// to a commit. It does not include the requested name.
	ErrRefNotFound = errors.New("pull-request branch ref not found")
	// ErrBranchOnly reports an explicit non-branch ref or a revision expression.
	ErrBranchOnly = errors.New("pull-request refs must be branches")
	// ErrComparisonUnavailable reports a repository graph that could not be
	// compared after both refs were authorized and resolved.
	ErrComparisonUnavailable = errors.New("pull-request comparison is unavailable")
	// Compatibility spellings for callers that distinguish the failure class by
	// name. They retain the same sentinel identity and disclosure behaviour.
	ErrMissingRef       = ErrRefNotFound
	ErrTagOnlyRef       = ErrBranchOnly
	ErrTagOnly          = ErrBranchOnly
	ErrInvalidRef       = ErrBranchOnly
	ErrMissingBranch    = ErrRefNotFound
	ErrInaccessibleFork = ErrNotFound
	ErrInaccessible     = ErrNotFound
)

// AccessService is the shared repository authorization authority.
type AccessService interface {
	Require(context.Context, repository.Principal, string, repository.Level) (repository.Repository, repository.Level, error)
}

// Runner is the bounded Git runner used for ref resolution.
type Runner interface {
	Run(context.Context, platformgit.Request) (platformgit.Result, error)
}

// DiffRunner is implemented by platformgit.Runner. Keeping it optional lets a
// small fake runner test authorization and ref failures without implementing a
// complete diff engine.
type DiffRunner interface {
	Runner
	Diff(context.Context, platformgit.DiffRequest) (platformgit.DiffResult, error)
}

// Store receives a fully resolved comparison. The service calls it only after
// access, ref resolution, merge-base, commit count, and diff summary succeed.
type Store interface {
	SaveComparison(context.Context, Comparison) error
}

// Service performs comparison authorization and Git resolution.
type Service struct {
	access AccessService
	runner Runner
	layout *storage.Layout
	store  Store
}

// NewService returns a comparison service. A store is optional while the pull
// request lifecycle is being assembled. If supplied, it receives the resolved
// comparison after all validation has passed.
func NewService(access AccessService, runner Runner, layout *storage.Layout, stores ...Store) *Service {
	service := &Service{access: access, runner: runner, layout: layout}
	if len(stores) > 0 {
		service.store = stores[0]
	}
	return service
}

// NewComparisonService is an explicit alias for callers that want the use case
// name at the construction site.
func NewComparisonService(access AccessService, runner Runner, layout *storage.Layout, stores ...Store) *Service {
	return NewService(access, runner, layout, stores...)
}

// CompareInput identifies the base and head sides of a comparison.
type CompareInput struct {
	Actor repository.Principal
	// RepositoryID is the base repository. BaseRepositoryID is accepted as a
	// more explicit spelling and takes precedence when present.
	RepositoryID     string
	BaseRepositoryID string
	HeadRepositoryID string
	BaseRef          string
	HeadRef          string
	// BaseBranch and HeadBranch are equivalent aliases for the ref fields.
	BaseBranch string
	HeadBranch string
	// PullRequestID is carried into a persistence implementation but is not
	// needed by the comparison itself.
	PullRequestID string
	Limits        platformgit.DiffLimits
	// ReadOnly bypasses the optional comparison store for preview reads.
	ReadOnly bool
}

// Comparison is the immutable result of resolving and comparing two branch
// refs at one point in time.
type Comparison struct {
	PullRequestID    string
	BaseRepositoryID string
	HeadRepositoryID string
	BaseRef          string
	HeadRef          string
	BaseOID          string
	HeadOID          string
	MergeBase        string
	MergeBaseOID     string
	CommitCount      int64
	Ahead            int64
	ChangedFiles     []platformgit.DiffFile
	Files            []platformgit.DiffFile
	ChangedFileCount int
	Additions        int
	Deletions        int
	PatchFingerprint string
	Diff             platformgit.DiffResult
	Truncated        bool
}

// Compare authorizes both repositories, resolves branch-only refs, computes
// the graph relationship and bounded diff, then records the result if a store
// was configured. No store call occurs on any denied or invalid path.
func (s *Service) Compare(ctx context.Context, input CompareInput) (Comparison, error) {
	if s == nil || s.access == nil || s.runner == nil || s.layout == nil {
		return Comparison{}, errors.New("comparison service is not configured")
	}
	baseID := input.BaseRepositoryID
	if baseID == "" {
		baseID = input.RepositoryID
	}
	if baseID == "" {
		return Comparison{}, ErrNotFound
	}
	headID := input.HeadRepositoryID
	if headID == "" {
		headID = baseID
	}
	var err error
	base, _, err := s.access.Require(ctx, input.Actor, baseID, repository.LevelRead)
	if err != nil {
		return Comparison{}, mapAccessError(err)
	}
	head := base
	if headID != baseID {
		head, _, err = s.access.Require(ctx, input.Actor, headID, repository.LevelRead)
		if err != nil {
			// This deliberately maps both an absent and a private fork to the
			// same response, before its storage identifier can be observed.
			return Comparison{}, mapAccessError(err)
		}
	}
	baseRef, err := branchName(input.BaseRef, input.BaseBranch)
	if err != nil {
		return Comparison{}, err
	}
	headRef, err := branchName(input.HeadRef, input.HeadBranch)
	if err != nil {
		return Comparison{}, err
	}
	basePath, err := s.layout.RepositoryPath(base.StorageID)
	if err != nil {
		return Comparison{}, err
	}
	headPath, err := s.layout.RepositoryPath(head.StorageID)
	if err != nil {
		return Comparison{}, err
	}
	baseOID, err := s.resolveBranch(ctx, basePath, baseRef)
	if err != nil {
		return Comparison{}, err
	}
	headOID, err := s.resolveBranch(ctx, headPath, headRef)
	if err != nil {
		return Comparison{}, err
	}

	alternates := comparisonAlternates(basePath, headPath)
	mergeBase, err := s.mergeBase(ctx, headPath, baseOID, headOID, alternates)
	if err != nil {
		return Comparison{}, fmt.Errorf("%w: merge base: %v", ErrComparisonUnavailable, err)
	}
	commitCount, err := s.commitCount(ctx, headPath, mergeBase, headOID, alternates)
	if err != nil {
		return Comparison{}, fmt.Errorf("%w: commit count: %v", ErrComparisonUnavailable, err)
	}

	diff, err := s.diff(ctx, headPath, baseOID, headOID, alternates, input.Limits)
	if err != nil {
		return Comparison{}, fmt.Errorf("%w: diff: %v", ErrComparisonUnavailable, err)
	}
	comparison := Comparison{
		PullRequestID:    input.PullRequestID,
		BaseRepositoryID: base.ID,
		HeadRepositoryID: head.ID,
		BaseRef:          baseRef,
		HeadRef:          headRef,
		BaseOID:          baseOID,
		HeadOID:          headOID,
		MergeBase:        mergeBase,
		MergeBaseOID:     mergeBase,
		CommitCount:      commitCount,
		Ahead:            commitCount,
		ChangedFiles:     diff.Files,
		Files:            diff.Files,
		ChangedFileCount: len(diff.Files),
		Additions:        diff.Additions,
		Deletions:        diff.Deletions,
		Diff:             diff,
		Truncated:        diff.Truncated,
	}
	comparison.PatchFingerprint = comparisonPatchFingerprint(comparison)
	if s.store != nil && !input.ReadOnly {
		if err := s.store.SaveComparison(ctx, comparison); err != nil {
			return Comparison{}, err
		}
	}
	return comparison, nil
}

// ResolveAndCompare is an alias used by callers that name the authorization
// and resolution steps explicitly.
func (s *Service) ResolveAndCompare(ctx context.Context, input CompareInput) (Comparison, error) {
	return s.Compare(ctx, input)
}

// CompareRefs is the argument-oriented form of Compare for transports that
// already hold the actor and the two repository/ref tuples separately.
func (s *Service) CompareRefs(ctx context.Context, actor repository.Principal, baseRepositoryID, baseRef, headRepositoryID, headRef string) (Comparison, error) {
	return s.Compare(ctx, CompareInput{
		Actor: actor, BaseRepositoryID: baseRepositoryID, HeadRepositoryID: headRepositoryID,
		BaseRef: baseRef, HeadRef: headRef,
	})
}

func branchName(primary, alias string) (string, error) {
	ref := primary
	if ref == "" {
		ref = alias
	}
	if ref == "" {
		return "", branchError(ErrBranchOnly)
	}
	if strings.HasPrefix(ref, "refs/tags/") {
		return "", branchError(ErrBranchOnly)
	}
	if strings.HasPrefix(ref, "refs/") {
		if !strings.HasPrefix(ref, "refs/heads/") {
			return "", branchError(ErrBranchOnly)
		}
		ref = strings.TrimPrefix(ref, "refs/heads/")
	}
	if ref == "" || ref == "HEAD" || strings.HasPrefix(ref, ".") || strings.HasSuffix(ref, ".") || strings.HasSuffix(ref, ".lock") || strings.ContainsAny(ref, "~^") || strings.Contains(ref, "@") {
		return "", branchError(ErrBranchOnly)
	}
	if err := platformgit.ValidateRevision(ref); err != nil {
		return "", branchError(ErrBranchOnly)
	}
	return ref, nil
}

func mapAccessError(err error) error {
	if errors.Is(err, repository.ErrNotFound) || errors.Is(err, repository.ErrForbidden) {
		return ErrNotFound
	}
	return err
}

func comparisonAlternates(basePath, headPath string) []string {
	if basePath == headPath {
		return nil
	}
	return []string{filepath.Join(basePath, "objects")}
}

func (s *Service) resolveBranch(ctx context.Context, repositoryPath, branch string) (string, error) {
	oid, err := readBranchOID(ctx, s.runner, repositoryPath, branch)
	if err != nil {
		return "", branchError(ErrRefNotFound)
	}
	return oid, nil
}

// readBranchOID distinguishes a missing branch from an operational Git error.
// Reconciliation must keep its pending record if Git cannot read the target.
func readBranchOID(ctx context.Context, runner Runner, repositoryPath, branch string) (string, error) {
	var output bytes.Buffer
	result, err := runner.Run(ctx, platformgit.Request{
		Service:        platformgit.ServiceRevParse,
		RepositoryPath: repositoryPath,
		Options:        []string{"--verify", "--quiet"},
		ServiceArgs:    []string{"refs/heads/" + branch},
		Stdout:         &output,
		Limits:         platformgit.Limits{Timeout: 10 * time.Second, MaxCapturedBytes: 256},
	})
	if result.ExitCode == 1 && !result.TimedOut && !result.Cancelled {
		return "", ErrRefNotFound
	}
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(output.String())
	if result.ExitCode != 0 || !validObjectID(oid) {
		return "", ErrRefNotFound
	}
	// A branch pointing at a tree or blob is not a usable pull-request head.
	output.Reset()
	result, err = runner.Run(ctx, platformgit.Request{
		Service:        platformgit.ServiceCatFile,
		RepositoryPath: repositoryPath,
		Options:        []string{"-t"},
		ServiceArgs:    []string{oid},
		Stdout:         &output,
		Limits:         platformgit.Limits{Timeout: 10 * time.Second, MaxCapturedBytes: 64},
	})
	if err != nil {
		return "", err
	}
	if result.ExitCode != 0 || strings.TrimSpace(output.String()) != "commit" {
		return "", ErrRefNotFound
	}
	return oid, nil
}

func branchError(kind error) error {
	return fmt.Errorf("%w: %w", kind, ErrNotFound)
}

func (s *Service) mergeBase(ctx context.Context, repositoryPath, baseOID, headOID string, alternates []string) (string, error) {
	var output bytes.Buffer
	result, err := s.runner.Run(ctx, platformgit.Request{
		Service:                    platformgit.ServiceMergeBase,
		RepositoryPath:             repositoryPath,
		ServiceArgs:                []string{baseOID, headOID},
		AlternateObjectDirectories: alternates,
		Stdout:                     &output,
		Limits:                     platformgit.Limits{Timeout: 10 * time.Second, MaxCapturedBytes: 256},
	})
	if err != nil || result.ExitCode != 0 {
		return "", errors.New("refs have no common ancestor")
	}
	oid := strings.TrimSpace(output.String())
	if !validObjectID(oid) {
		return "", errors.New("Git returned an invalid merge base")
	}
	return oid, nil
}

func (s *Service) commitCount(ctx context.Context, repositoryPath, mergeBase, headOID string, alternates []string) (int64, error) {
	var output bytes.Buffer
	result, err := s.runner.Run(ctx, platformgit.Request{
		Service:                    platformgit.ServiceRevList,
		RepositoryPath:             repositoryPath,
		Options:                    []string{"--count"},
		ServiceArgs:                []string{headOID, "^" + mergeBase},
		AlternateObjectDirectories: alternates,
		Stdout:                     &output,
		Limits:                     platformgit.Limits{Timeout: 10 * time.Second, MaxCapturedBytes: 64},
	})
	if err != nil || result.ExitCode != 0 {
		return 0, errors.New("Git could not count commits")
	}
	count, err := strconv.ParseInt(strings.TrimSpace(output.String()), 10, 64)
	if err != nil || count < 0 {
		return 0, errors.New("Git returned an invalid commit count")
	}
	return count, nil
}

func (s *Service) diff(ctx context.Context, repositoryPath, baseOID, headOID string, alternates []string, limits platformgit.DiffLimits) (platformgit.DiffResult, error) {
	differ, ok := s.runner.(DiffRunner)
	if !ok {
		return platformgit.DiffResult{Files: []platformgit.DiffFile{}, ChangedFiles: []platformgit.DiffFile{}}, nil
	}
	return differ.Diff(ctx, platformgit.DiffRequest{
		RepositoryPath:             repositoryPath,
		Base:                       baseOID,
		Head:                       headOID,
		AlternateObjectDirectories: alternates,
		Limits:                     limits,
	})
}

func validObjectID(value string) bool {
	if len(value) < 40 || len(value) > 128 {
		return false
	}
	for _, c := range value {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}
