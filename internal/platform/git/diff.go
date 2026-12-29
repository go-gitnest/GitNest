package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DiffLimits bounds a comparison before any untrusted repository output is
// materialized. Zero values use the instance's fixed diff defaults.
type DiffLimits struct {
	MaxFileBytes int64
	MaxFiles     int
	MaxBytes     int64
	Timeout      time.Duration
}

const (
	DefaultDiffMaxFileBytes       = 2 << 20
	DefaultDiffMaxFiles           = 300
	DefaultDiffMaxBytes           = 32 << 20
	DefaultDiffTimeout            = 10 * time.Second
	DefaultDiffLazyThresholdBytes = 400 << 10
	DefaultDiffLazyThresholdLines = 2000
	maxDiffFileBytes              = 64 << 20
	maxDiffBytes                  = 256 << 20
	maxDiffFiles                  = 10000
	maxDiffTimeout                = 60 * time.Second
	maxDiffPathBytes              = 4096
	maxDiffMetadataBytes          = maxDiffFiles*(2*maxDiffPathBytes+256) + 4096
)

// DefaultDiffLimits returns the documented per-file, per-request, file-count,
// and wall-clock bounds.
func DefaultDiffLimits() DiffLimits {
	return DiffLimits{
		MaxFileBytes: DefaultDiffMaxFileBytes,
		MaxFiles:     DefaultDiffMaxFiles,
		MaxBytes:     DefaultDiffMaxBytes,
		Timeout:      DefaultDiffTimeout,
	}
}

func (l DiffLimits) withDefaults() (DiffLimits, error) {
	if l.MaxFileBytes == 0 {
		l.MaxFileBytes = DefaultDiffMaxFileBytes
	}
	if l.MaxFiles == 0 {
		l.MaxFiles = DefaultDiffMaxFiles
	}
	if l.MaxBytes == 0 {
		l.MaxBytes = DefaultDiffMaxBytes
	}
	if l.Timeout == 0 {
		l.Timeout = DefaultDiffTimeout
	}
	if l.MaxFileBytes > maxDiffFileBytes {
		l.MaxFileBytes = maxDiffFileBytes
	}
	if l.MaxBytes > maxDiffBytes {
		l.MaxBytes = maxDiffBytes
	}
	if l.MaxFiles > maxDiffFiles {
		l.MaxFiles = maxDiffFiles
	}
	if l.Timeout > maxDiffTimeout {
		l.Timeout = maxDiffTimeout
	}
	if l.MaxFileBytes < 1 || l.MaxFiles < 1 || l.MaxBytes < 1 || l.Timeout <= 0 {
		return DiffLimits{}, fmt.Errorf("diff limits must be positive")
	}
	return l, nil
}

// DiffRequest identifies two already-resolved revisions. Repository paths are
// derived by the caller from storage identifiers. Alternate object directories
// are used for a fork comparison and are checked by Runner.Run.
type DiffRequest struct {
	RepositoryPath             string
	Base                       string
	Head                       string
	AlternateObjectDirectories []string
	Limits                     DiffLimits
	// Offset skips changed files in the raw diff order before patches are built.
	Offset int
	// DeferLargePatches applies the inline threshold in addition to the hard caps.
	DeferLargePatches bool
}

// DiffFile is one changed path in a bounded comparison.
type DiffFile struct {
	Path             string `json:"path"`
	OldPath          string `json:"old_path"`
	Status           string `json:"status"`
	ChangeType       string `json:"change_type"`
	OldMode          string `json:"old_mode"`
	NewMode          string `json:"new_mode"`
	RenameScore      int    `json:"rename_score"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Patch            string `json:"patch"`
	PatchBytes       int64  `json:"patch_bytes"`
	Binary           bool   `json:"binary"`
	Submodule        bool   `json:"submodule"`
	Symlink          bool   `json:"symlink"`
	ModeChanged      bool   `json:"mode_changed"`
	Truncated        bool   `json:"truncated"`
	TruncationReason string `json:"truncation_reason,omitempty"`
	// PatchDeferred indicates that the page intentionally omitted a complete
	// patch because it crossed the lazy threshold. The file can be loaded by
	// the pull-request diff service.
	PatchDeferred bool `json:"patch_deferred"`
}

// DiffResult is the complete metadata that fits within the configured limits.
// Truncated means at least one file, patch, or the computation itself was
// bounded. A truncated result is still safe to display as an incomplete result.
type DiffResult struct {
	Files        []DiffFile
	ChangedFiles []DiffFile
	FileCount    int
	// TotalFiles is nil if a limit prevented counting the entire raw diff.
	TotalFiles       *int
	NextOffset       *int
	Additions        int
	Deletions        int
	TotalBytes       int64
	Truncated        bool
	TimedOut         bool
	TruncationReason string
}

// Diff computes a per-file diff with file, file-count, total-byte, and wall
// clock caps. It streams each Git command into a bounded buffer and returns a
// truncation marker when a cap is reached.
func (r *Runner) Diff(ctx context.Context, request DiffRequest) (DiffResult, error) {
	limits, err := request.validate()
	if err != nil {
		return DiffResult{}, err
	}

	operationCtx, cancel := context.WithTimeout(ctx, limits.Timeout)
	defer cancel()

	scan := rawDiffScan{offset: request.Offset, limit: limits.MaxFiles}
	reason, err := r.diffMetadata(operationCtx, request, limits, &scan)
	if err != nil {
		return DiffResult{}, err
	}
	result := DiffResult{Files: make([]DiffFile, 0, len(scan.files))}
	if reason == "" {
		total := scan.total
		result.TotalFiles = &total
	} else {
		markDiffTruncated(&result, reason)
		result.TimedOut = reason == "time"
	}
	for index, entry := range scan.files {
		file, err := r.diffPatch(operationCtx, request, limits, entry, limits.MaxBytes-result.TotalBytes)
		if err != nil {
			return DiffResult{}, err
		}
		result.TotalBytes += file.PatchBytes
		result.Additions += file.Additions
		result.Deletions += file.Deletions
		result.Files = append(result.Files, file)
		if file.Truncated {
			markDiffTruncated(&result, file.TruncationReason)
		}
		if file.TruncationReason == "time" || file.TruncationReason == "total_bytes" {
			result.TimedOut = file.TruncationReason == "time"
			break
		}
		if result.TotalBytes >= limits.MaxBytes && index+1 < len(scan.files) {
			markDiffTruncated(&result, "total_bytes")
			break
		}
	}
	result.ChangedFiles = result.Files
	result.FileCount = len(result.Files)
	if scan.total > result.FileCount {
		markDiffTruncated(&result, "file_count")
	}
	if next := request.Offset + result.FileCount; result.FileCount > 0 && next < scan.total {
		result.NextOffset = &next
	}
	return result, nil
}

// ErrDiffFileNotFound means the requested path is absent from the changed files.
var ErrDiffFileNotFound = errors.New("changed file not found")

// DiffFile builds one patch from the same raw metadata as Diff. The file and
// request byte limits still apply when the inline threshold is bypassed.
func (r *Runner) DiffFile(ctx context.Context, request DiffRequest, path string) (DiffFile, error) {
	limits, err := request.validate()
	if err != nil {
		return DiffFile{}, err
	}
	if path == "" || ValidateRepositoryPath(path) != nil {
		return DiffFile{}, ErrDiffFileNotFound
	}
	operationCtx, cancel := context.WithTimeout(ctx, limits.Timeout)
	defer cancel()

	scan := rawDiffScan{path: path, limit: 1}
	reason, err := r.diffMetadata(operationCtx, request, limits, &scan)
	if err != nil {
		return DiffFile{}, err
	}
	if len(scan.files) == 0 {
		if reason != "" {
			return DiffFile{}, fmt.Errorf("changed-file metadata is incomplete: %s", reason)
		}
		return DiffFile{}, ErrDiffFileNotFound
	}
	request.DeferLargePatches = false
	return r.diffPatch(operationCtx, request, limits, scan.files[0], limits.MaxBytes)
}

func (request DiffRequest) validate() (DiffLimits, error) {
	if err := ValidateRevision(request.Base); err != nil {
		return DiffLimits{}, err
	}
	if err := ValidateRevision(request.Head); err != nil {
		return DiffLimits{}, err
	}
	if request.RepositoryPath == "" {
		return DiffLimits{}, fmt.Errorf("a repository path is required")
	}
	if request.Offset < 0 {
		return DiffLimits{}, fmt.Errorf("diff offset must be non-negative")
	}
	return request.Limits.withDefaults()
}

func (r *Runner) diffMetadata(ctx context.Context, request DiffRequest, limits DiffLimits, scan *rawDiffScan) (string, error) {
	result, err := r.Run(ctx, Request{
		Service:                    ServiceDiff,
		RepositoryPath:             request.RepositoryPath,
		Options:                    []string{"--raw", "-z", "--no-abbrev", "--find-renames", "--find-copies", "-l10000", "--no-ext-diff", "--no-textconv"},
		ServiceArgs:                []string{request.Base, request.Head},
		AlternateObjectDirectories: request.AlternateObjectDirectories,
		Stdout:                     scan,
		Limits:                     Limits{Timeout: limits.Timeout, MaxCapturedBytes: maxDiffMetadataBytes},
	})
	switch {
	case result.TimedOut || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "time", nil
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(err, ErrOutputLimit):
		return "metadata_bytes", nil
	case err != nil:
		return "", err
	case scan.invalid || scan.file.Status != "" || len(scan.fragment) != 0:
		return "metadata", nil
	default:
		return "", nil
	}
}

func (r *Runner) diffPatch(ctx context.Context, request DiffRequest, limits DiffLimits, file DiffFile, remaining int64) (DiffFile, error) {
	if file.Path == "" || file.OldPath == "" || ValidateRepositoryPath(file.Path) != nil || ValidateRepositoryPath(file.OldPath) != nil {
		return withoutPatch(file, "unsafe_path"), nil
	}
	if remaining <= 0 {
		return withoutPatch(file, "total_bytes"), nil
	}
	captureLimit, limitReason := limits.MaxFileBytes, "file_bytes"
	if remaining < captureLimit {
		captureLimit, limitReason = remaining, "total_bytes"
	}
	if request.DeferLargePatches && DefaultDiffLazyThresholdBytes < captureLimit {
		captureLimit, limitReason = DefaultDiffLazyThresholdBytes, "lazy_threshold"
	}

	paths := []string{file.Path}
	options := []string{"--patch", "--no-color", "--full-index", "--binary", "--no-ext-diff", "--no-textconv"}
	if file.Path != file.OldPath {
		paths = append(paths, file.OldPath)
		options = append(options, "--find-renames", "--find-copies", "--diff-filter="+file.Status)
	} else {
		options = append(options, "--no-renames")
	}
	var patch bytes.Buffer
	result, err := r.Run(ctx, Request{
		Service:                    ServiceDiff,
		RepositoryPath:             request.RepositoryPath,
		Options:                    options,
		ServiceArgs:                []string{request.Base, request.Head},
		Paths:                      paths,
		exactPaths:                 true,
		AlternateObjectDirectories: request.AlternateObjectDirectories,
		Stdout:                     &patch,
		Limits:                     Limits{Timeout: limits.Timeout, MaxCapturedBytes: captureLimit},
	})
	switch {
	case result.TimedOut || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return withoutPatch(file, "time"), nil
	case ctx.Err() != nil:
		return DiffFile{}, ctx.Err()
	case errors.Is(err, ErrOutputLimit):
		return withoutPatch(file, limitReason), nil
	case err != nil:
		return DiffFile{}, err
	case request.DeferLargePatches && bytes.Count(patch.Bytes(), []byte{'\n'}) > DefaultDiffLazyThresholdLines:
		return withoutPatch(file, "lazy_threshold"), nil
	case patch.Len() == 0:
		return withoutPatch(file, "patch_unavailable"), nil
	}
	file.Patch = patch.String()
	file.PatchBytes = int64(patch.Len())
	file.Binary = isBinaryPatch(file.Patch)
	file.Additions, file.Deletions = countPatchLines(file.Patch, file.Binary)
	return file, nil
}

var diffGlobEscaper = strings.NewReplacer("*", `\*`, "?", `\?`, "[", `\[`)

func exactDiffPathspec(path string) string {
	// Force Git's glob matcher with an escape at the first byte. A plain
	// literal path also matches descendants when the path is a directory on
	// one side of the diff. Escape all metacharacters to match one entry.
	return `:(top,glob)\` + path[:1] + diffGlobEscaper.Replace(path[1:])
}

func withoutPatch(file DiffFile, reason string) DiffFile {
	file.Truncated = true
	file.TruncationReason = reason
	file.PatchDeferred = reason == "lazy_threshold"
	return file
}

func markDiffTruncated(result *DiffResult, reason string) {
	result.Truncated = true
	if result.TruncationReason == "" {
		result.TruncationReason = reason
	}
}

// GenerateDiff is a convenience form for callers that hold a Runner interface
// rather than a concrete runner.
func GenerateDiff(ctx context.Context, runner interface {
	Diff(context.Context, DiffRequest) (DiffResult, error)
}, request DiffRequest) (DiffResult, error) {
	return runner.Diff(ctx, request)
}

// rawDiffScan counts NUL-delimited raw records while retaining at most a page
// of metadata. A rename or copy consumes two paths but counts as one file.
type rawDiffScan struct {
	offset   int
	limit    int
	path     string
	files    []DiffFile
	total    int
	fragment []byte
	file     DiffFile
	invalid  bool
}

func (s *rawDiffScan) Write(p []byte) (int, error) {
	written := len(p)
	for len(p) > 0 && !s.invalid {
		field, rest, complete := bytes.Cut(p, []byte{0})
		if len(s.fragment)+len(field) > maxDiffPathBytes {
			s.invalid = true
			break
		}
		if !complete {
			s.fragment = append(s.fragment, field...)
			break
		}
		if len(s.fragment) > 0 {
			field = append(s.fragment, field...)
			s.fragment = field[:0]
		}
		s.readField(field)
		p = rest
	}
	return written, nil
}

func (s *rawDiffScan) readField(field []byte) {
	if s.file.Status == "" {
		fields := strings.Fields(string(field))
		if len(fields) != 5 || !strings.HasPrefix(fields[0], ":") {
			s.invalid = true
			return
		}
		oldMode, newMode, status := fields[0][1:], fields[1], fields[4]
		changeType := status[:1]
		score, _ := strconv.Atoi(status[1:])
		s.file = DiffFile{
			Status:      changeType,
			ChangeType:  changeType,
			OldMode:     oldMode,
			NewMode:     newMode,
			RenameScore: score,
			Submodule:   oldMode == "160000" || newMode == "160000",
			Symlink:     oldMode == "120000" || newMode == "120000",
			ModeChanged: oldMode != newMode,
		}
		return
	}
	if len(field) == 0 {
		s.invalid = true
		return
	}
	if s.file.OldPath == "" && (s.file.Status == "R" || s.file.Status == "C") {
		s.file.OldPath = string(field)
		return
	}
	if len(s.files) < s.limit && s.total >= s.offset && (s.path == "" || string(field) == s.path) {
		s.file.Path = string(field)
		if s.file.OldPath == "" {
			s.file.OldPath = s.file.Path
		}
		s.files = append(s.files, s.file)
	}
	s.total++
	s.file = DiffFile{}
}

func isBinaryPatch(patch string) bool {
	return strings.Contains(patch, "Binary files ") || strings.Contains(patch, "GIT binary patch")
}

func countPatchLines(patch string, binary bool) (int, int) {
	if binary {
		return 0, 0
	}
	additions, deletions := 0, 0
	for _, line := range strings.Split(patch, "\n") {
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++ ") {
			additions++
		}
		if strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "--- ") {
			deletions++
		}
	}
	return additions, deletions
}
