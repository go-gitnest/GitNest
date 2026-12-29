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
	DefaultDiffMaxFileBytes = 2 << 20
	DefaultDiffMaxFiles     = 300
	DefaultDiffMaxBytes     = 32 << 20
	DefaultDiffTimeout      = 10 * time.Second
	maxDiffFileBytes        = 64 << 20
	maxDiffBytes            = 256 << 20
	maxDiffFiles            = 10000
	maxDiffTimeout          = 60 * time.Second
	maxDiffPathBytes        = 4096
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
}

// DiffFile is one changed path in a bounded comparison.
type DiffFile struct {
	Path             string
	OldPath          string
	Status           string
	ChangeType       string
	OldMode          string
	NewMode          string
	RenameScore      int
	Additions        int
	Deletions        int
	Patch            string
	PatchBytes       int64
	Binary           bool
	Submodule        bool
	Symlink          bool
	ModeChanged      bool
	Truncated        bool
	TruncationReason string
}

// DiffResult is the complete metadata that fits within the configured limits.
// Truncated means at least one file, patch, or the computation itself was
// bounded. A truncated result is still safe to display as an incomplete result.
type DiffResult struct {
	Files            []DiffFile
	ChangedFiles     []DiffFile
	FileCount        int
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
	limits, err := request.Limits.withDefaults()
	if err != nil {
		return DiffResult{}, err
	}
	if err := ValidateRevision(request.Base); err != nil {
		return DiffResult{}, err
	}
	if err := ValidateRevision(request.Head); err != nil {
		return DiffResult{}, err
	}
	if request.RepositoryPath == "" {
		return DiffResult{}, fmt.Errorf("a repository path is required")
	}

	operationCtx, cancel := context.WithTimeout(ctx, limits.Timeout)
	defer cancel()

	// Raw metadata is bounded independently of patch bytes. A path is capped by
	// the Git argument bound in normal requests, and the multiplier keeps the
	// metadata process finite even for a crafted repository.
	metadataLimit := int64(limits.MaxFiles)*(maxDiffPathBytes+256) + 4096
	if metadataLimit < 1<<20 {
		metadataLimit = 1 << 20
	}
	var raw bytes.Buffer
	metadataResult, metadataErr := r.Run(operationCtx, Request{
		Service:                    ServiceDiff,
		RepositoryPath:             request.RepositoryPath,
		Options:                    []string{"--raw", "-z", "--no-abbrev", "--find-renames", "--find-copies", "-l10000", "--no-ext-diff", "--no-textconv"},
		ServiceArgs:                []string{request.Base, request.Head},
		AlternateObjectDirectories: request.AlternateObjectDirectories,
		Stdout:                     &raw,
		Limits:                     Limits{Timeout: limits.Timeout, MaxCapturedBytes: metadataLimit},
	})
	if metadataResult.TimedOut || errors.Is(operationCtx.Err(), context.DeadlineExceeded) {
		return DiffResult{Truncated: true, TimedOut: true, TruncationReason: "time", Files: []DiffFile{}, ChangedFiles: []DiffFile{}}, nil
	}
	if ctx.Err() != nil {
		return DiffResult{}, ctx.Err()
	}
	if metadataErr != nil && !errors.Is(metadataErr, ErrOutputLimit) {
		return DiffResult{}, metadataErr
	}

	entries, metadataTruncated := parseRawDiff(raw.Bytes(), limits.MaxFiles)
	result := DiffResult{Files: make([]DiffFile, 0, len(entries)), Truncated: metadataTruncated || errors.Is(metadataErr, ErrOutputLimit)}
	if errors.Is(metadataErr, ErrOutputLimit) {
		result.TruncationReason = "metadata_bytes"
	} else if metadataTruncated {
		result.TruncationReason = "file_count"
	}
	for index, entry := range entries {
		file := entry.file
		if index >= limits.MaxFiles {
			markDiffTruncated(&result, "file_count")
			break
		}
		if operationCtx.Err() != nil {
			markDiffTruncated(&result, "time")
			result.TimedOut = errors.Is(operationCtx.Err(), context.DeadlineExceeded)
			file.TruncationReason = result.TruncationReason
			break
		}
		if err := ValidateRepositoryPath(file.Path); err != nil || (file.OldPath != "" && ValidateRepositoryPath(file.OldPath) != nil) {
			// Git paths containing control characters cannot safely travel through
			// the runner's path separator. Keep their metadata and mark the result
			// incomplete rather than attempting an unsafe invocation.
			file.Truncated = true
			markDiffTruncated(&result, "unsafe_path")
			file.TruncationReason = result.TruncationReason
			result.Files = append(result.Files, file)
			continue
		}
		remaining := limits.MaxBytes - result.TotalBytes
		if remaining <= 0 {
			markDiffTruncated(&result, "total_bytes")
			file.Truncated = true
			file.TruncationReason = result.TruncationReason
			result.Files = append(result.Files, file)
			break
		}
		captureLimit := limits.MaxFileBytes
		totalLimit := false
		if remaining < captureLimit {
			captureLimit = remaining
			totalLimit = true
		}

		var patch bytes.Buffer
		patchResult, patchErr := r.Run(operationCtx, Request{
			Service:                    ServiceDiff,
			RepositoryPath:             request.RepositoryPath,
			Options:                    []string{"--no-color", "--full-index", "--binary", "--find-renames", "-l10000", "--no-ext-diff", "--no-textconv"},
			ServiceArgs:                []string{request.Base, request.Head},
			Paths:                      []string{file.Path},
			AlternateObjectDirectories: request.AlternateObjectDirectories,
			Stdout:                     &patch,
			Limits:                     Limits{Timeout: limits.Timeout, MaxCapturedBytes: captureLimit},
		})
		if patchResult.TimedOut || errors.Is(operationCtx.Err(), context.DeadlineExceeded) {
			markDiffTruncated(&result, "time")
			result.TimedOut = true
			file.Truncated = true
			file.TruncationReason = result.TruncationReason
			result.Files = append(result.Files, file)
			break
		}
		if ctx.Err() != nil {
			return DiffResult{}, ctx.Err()
		}
		if errors.Is(patchErr, ErrOutputLimit) {
			file.Truncated = true
			if totalLimit {
				markDiffTruncated(&result, "total_bytes")
				file.TruncationReason = result.TruncationReason
				result.Files = append(result.Files, file)
				break
			}
			markDiffTruncated(&result, "file_bytes")
			// A per-file cap deliberately omits the partial patch. The metadata
			// remains available so a caller can show a too-large marker.
			file.TruncationReason = result.TruncationReason
			result.Files = append(result.Files, file)
			continue
		}
		if patchErr != nil {
			return DiffResult{}, patchErr
		}
		file.Patch = patch.String()
		file.PatchBytes = int64(patch.Len())
		file.Binary = isBinaryPatch(file.Patch)
		file.Additions, file.Deletions = countPatchLines(file.Patch, file.Binary)
		result.TotalBytes += file.PatchBytes
		result.Additions += file.Additions
		result.Deletions += file.Deletions
		result.Files = append(result.Files, file)
		if result.TotalBytes >= limits.MaxBytes && index+1 < len(entries) {
			markDiffTruncated(&result, "total_bytes")
			break
		}
	}
	if len(result.Files) < len(entries) {
		markDiffTruncated(&result, "file_count")
	}
	result.ChangedFiles = result.Files
	result.FileCount = len(result.Files)
	return result, nil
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

type rawDiffEntry struct {
	file DiffFile
}

func parseRawDiff(raw []byte, maxFiles int) ([]rawDiffEntry, bool) {
	parts := bytes.Split(raw, []byte{0})
	entries := make([]rawDiffEntry, 0, minInt(len(parts), maxFiles))
	truncated := false
	for index := 0; index < len(parts); {
		if len(parts[index]) == 0 {
			index++
			continue
		}
		meta := string(parts[index])
		if !strings.HasPrefix(meta, ":") {
			truncated = true
			break
		}
		index++
		fields := strings.Fields(strings.TrimPrefix(meta, ":"))
		if len(fields) != 5 || index >= len(parts) {
			truncated = true
			break
		}
		oldMode, newMode, status := fields[0], fields[1], fields[4]
		oldPath := string(parts[index])
		index++
		newPath := oldPath
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if index >= len(parts) {
				truncated = true
				break
			}
			newPath = string(parts[index])
			index++
		}
		changeType := status
		renameScore := 0
		if len(changeType) > 0 && changeType[len(changeType)-1] >= '0' && changeType[len(changeType)-1] <= '9' {
			score, scoreErr := strconv.Atoi(changeType[1:])
			if scoreErr == nil {
				renameScore = score
			}
			changeType = changeType[:1]
		}
		file := DiffFile{
			Path:        newPath,
			OldPath:     oldPath,
			Status:      changeType,
			ChangeType:  changeType,
			OldMode:     oldMode,
			NewMode:     newMode,
			RenameScore: renameScore,
			Submodule:   oldMode == "160000" || newMode == "160000",
			Symlink:     oldMode == "120000" || newMode == "120000",
			ModeChanged: oldMode != newMode,
		}
		entries = append(entries, rawDiffEntry{file: file})
		if len(entries) >= maxFiles {
			// There may be more records. The caller does not need to parse them to
			// know that the file cap was reached.
			if index < len(parts) && len(parts[index]) > 0 {
				truncated = true
			}
			break
		}
	}
	return entries, truncated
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

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
