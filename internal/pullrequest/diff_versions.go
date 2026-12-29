package pullrequest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
)

// DiffVersion is the immutable comparison snapshot a review anchor refers to.
// A thread keeps this value after the pull request moves on, which makes its
// original code context readable alongside the current comparison.
type DiffVersion struct {
	ID               string
	PullRequestID    string
	BaseOID          string
	HeadOID          string
	PatchFingerprint string
	CreatedAt        time.Time
}

// PullRequestVersion is the storage-oriented name used by the roadmap. Keep
// the shorter DiffVersion spelling for service payloads.
type PullRequestVersion = DiffVersion

// diffFingerprint is deliberately derived from the bounded comparison result.
// The object IDs make a force-pushed replacement a distinct snapshot even when
// Git happens to produce an identical textual patch.
type diffFingerprint struct {
	BaseOID          string
	HeadOID          string
	Files            []diffFingerprintFile
	Additions        int
	Deletions        int
	Truncated        bool
	TruncationReason string
}

type diffFingerprintFile struct {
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

func comparisonPatchFingerprint(comparison Comparison) string {
	if comparison.PatchFingerprint != "" {
		return comparison.PatchFingerprint
	}
	files := comparisonFiles(comparison)
	canonical := diffFingerprint{
		BaseOID: comparison.BaseOID, HeadOID: comparison.HeadOID,
		Additions: comparison.Additions, Deletions: comparison.Deletions,
		Truncated: comparison.Truncated, TruncationReason: comparison.Diff.TruncationReason,
		Files: make([]diffFingerprintFile, 0, len(files)),
	}
	for _, file := range files {
		canonical.Files = append(canonical.Files, diffFingerprintFile{
			Path: file.Path, OldPath: file.OldPath, Status: file.Status, ChangeType: file.ChangeType,
			OldMode: file.OldMode, NewMode: file.NewMode, RenameScore: file.RenameScore,
			Additions: file.Additions, Deletions: file.Deletions, Patch: file.Patch,
			PatchBytes: file.PatchBytes, Binary: file.Binary, Submodule: file.Submodule,
			Symlink: file.Symlink, ModeChanged: file.ModeChanged,
			Truncated: file.Truncated, TruncationReason: file.TruncationReason,
		})
	}
	payload, err := json.Marshal(canonical)
	if err != nil {
		// All fields are concrete values, so this is unreachable. Keep a stable
		// fallback if the representation ever gains an unsupported field.
		payload = []byte(fmt.Sprintf("%s:%s", comparison.BaseOID, comparison.HeadOID))
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

var diffHunkPattern = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// anchorMatchesComparison requires evidence from both versions at the original
// coordinates. Repeated lines can match only when the file patch is identical.
func anchorMatchesComparison(anchor ReviewAnchor, fingerprint string, comparison Comparison) bool {
	oldPatch, oldLine, ok := strings.Cut(fingerprint, ":")
	if !ok {
		return false
	}
	current := comparisonAnchorFingerprint(comparison, anchor)
	newPatch, newLine, ok := strings.Cut(current, ":")
	return ok && (oldPatch == newPatch || (oldLine != "" && oldLine == newLine))
}

func comparisonAnchorFingerprint(comparison Comparison, anchor ReviewAnchor) string {
	var fingerprint string
	found := false
	for _, file := range comparisonFiles(comparison) {
		filePath := file.Path
		if anchor.Side == DiffSideLeft {
			filePath = file.OldPath
		}
		if filePath != anchor.FilePath {
			continue
		}
		if found || file.Truncated || file.PatchDeferred || file.Patch == "" || file.Binary {
			return ""
		}
		found = true
		fingerprint = patchLineFingerprint(file, anchor.Side, anchor.Line)
	}
	return fingerprint
}

func comparisonFiles(comparison Comparison) []platformgit.DiffFile {
	if len(comparison.Diff.Files) > 0 {
		return comparison.Diff.Files
	}
	if len(comparison.Files) > 0 {
		return comparison.Files
	}
	return comparison.ChangedFiles
}

func patchLineFingerprint(file platformgit.DiffFile, side DiffSide, wanted int) string {
	oldLine, newLine := 0, 0
	inHunk := false
	lines := strings.Split(file.Patch, "\n")
	counts := make(map[string]int)
	var content, position string
	for index, line := range lines {
		if matches := diffHunkPattern.FindStringSubmatch(line); matches != nil {
			oldLine = mustParseDiffLine(matches[1])
			newLine = mustParseDiffLine(matches[3])
			inHunk = true
			continue
		}
		if !inHunk || line == "" {
			continue
		}
		lineNumber, oppositeLine := newLine, oldLine
		if side == DiffSideLeft {
			lineNumber, oppositeLine = oldLine, newLine
		}
		switch line[0] {
		case ' ':
			oldLine++
			newLine++
		case '-':
			oldLine++
			if side != DiffSideLeft {
				continue
			}
		case '+':
			newLine++
			if side != DiffSideRight {
				continue
			}
		default:
			continue
		}
		counts[line[1:]]++
		if lineNumber == wanted {
			if position != "" {
				return ""
			}
			content = line[1:]
			position = string(line[0]) + strconv.Itoa(oppositeLine)
			if index+1 < len(lines) && lines[index+1] == `\ No newline at end of file` {
				position += ":no-newline"
			}
		}
	}
	if position == "" {
		return ""
	}
	location := file.OldPath + "\x00" + file.Path + "\x00" + string(side) + "\x00" + strconv.Itoa(wanted) + "\x00"
	patch := sha256.Sum256([]byte(location + file.Patch))
	if counts[content] != 1 {
		return hex.EncodeToString(patch[:]) + ":"
	}
	line := sha256.Sum256([]byte(location + position + "\x00" + content))
	return hex.EncodeToString(patch[:]) + ":" + hex.EncodeToString(line[:])
}

func mustParseDiffLine(value string) int {
	line, err := strconv.Atoi(value)
	if err != nil || line < 0 {
		return 0
	}
	return line
}
