package git

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestDiffDetectsRenameBinarySubmoduleSymlinkAndMode(t *testing.T) {
	h := newHarness(t)
	path := h.initBare("01920000-0000-7000-8000-000000000070")
	initial := plumbingCommit(t, h.gitPath, path, plumbingTree(t, h.gitPath, path, "100644 blob "+plumbingBlob(t, h.gitPath, path, "root\n")+"\troot.txt\n"), "", "initial")

	oldBlob := plumbingBlob(t, h.gitPath, path, "same content\n")
	baseBinary := plumbingBlob(t, h.gitPath, path, "base\x00binary\n")
	baseLink := plumbingBlob(t, h.gitPath, path, "target-a\n")
	modeBlob := plumbingBlob(t, h.gitPath, path, "mode\n")
	baseTree := plumbingTree(t, h.gitPath, path,
		"100644 blob "+baseBinary+"\tbin.dat\n"+
			"100644 blob "+modeBlob+"\tmode.txt\n"+
			"120000 blob "+baseLink+"\tlink\n"+
			"160000 commit "+initial+"\tsubmodule\n"+
			"100644 blob "+oldBlob+"\told.txt\n")
	base := plumbingCommit(t, h.gitPath, path, baseTree, initial, "base")
	updateRef(t, h.gitPath, path, "main", base)

	headBinary := plumbingBlob(t, h.gitPath, path, "head\x00binary\n")
	headLink := plumbingBlob(t, h.gitPath, path, "target-b\n")
	headTree := plumbingTree(t, h.gitPath, path,
		"100644 blob "+headBinary+"\tbin.dat\n"+
			"100755 blob "+modeBlob+"\tmode.txt\n"+
			"120000 blob "+headLink+"\tlink\n"+
			"160000 commit "+base+"\tsubmodule\n"+
			"100644 blob "+oldBlob+"\tnew.txt\n")
	head := plumbingCommit(t, h.gitPath, path, headTree, base, "head")

	result, err := h.runner.Diff(context.Background(), DiffRequest{
		RepositoryPath: path,
		Base:           base,
		Head:           head,
		Limits:         DiffLimits{MaxFileBytes: 1 << 20, MaxFiles: 20, MaxBytes: 4 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Truncated {
		t.Fatalf("fixture diff was truncated: %+v", result)
	}
	rename := diffFile(result.Files, "new.txt")
	if rename == nil || rename.Status != "R" || rename.OldPath != "old.txt" {
		t.Fatalf("rename result = %+v", rename)
	}
	binary := diffFile(result.Files, "bin.dat")
	if binary == nil || !binary.Binary {
		t.Fatalf("binary result = %+v", binary)
	}
	symlink := diffFile(result.Files, "link")
	if symlink == nil || !symlink.Symlink {
		t.Fatalf("symlink result = %+v", symlink)
	}
	submodule := diffFile(result.Files, "submodule")
	if submodule == nil || !submodule.Submodule {
		t.Fatalf("submodule result = %+v", submodule)
	}
	mode := diffFile(result.Files, "mode.txt")
	if mode == nil || !mode.ModeChanged {
		t.Fatalf("mode result = %+v", mode)
	}
}

func TestDiffReturnsTruncationMarkerAtFileCap(t *testing.T) {
	h := newHarness(t)
	path := h.initBare("01920000-0000-7000-8000-000000000071")
	baseBlob := plumbingBlob(t, h.gitPath, path, "old\n")
	baseTree := plumbingTree(t, h.gitPath, path, "100644 blob "+baseBlob+"\tfile.txt\n")
	base := plumbingCommit(t, h.gitPath, path, baseTree, "", "base")
	headBlob := plumbingBlob(t, h.gitPath, path, strings.Repeat("new line\n", 200))
	headTree := plumbingTree(t, h.gitPath, path, "100644 blob "+headBlob+"\tfile.txt\n")
	head := plumbingCommit(t, h.gitPath, path, headTree, base, "head")

	result, err := h.runner.Diff(context.Background(), DiffRequest{
		RepositoryPath: path,
		Base:           base,
		Head:           head,
		Limits:         DiffLimits{MaxFileBytes: 64, MaxFiles: 10, MaxBytes: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Truncated || len(result.Files) != 1 || !result.Files[0].Truncated || result.Files[0].Patch != "" {
		t.Fatalf("result = %+v, want a file truncation marker and no partial patch", result)
	}
}

func TestDiffPageRespectsTotalPatchByteCap(t *testing.T) {
	h := newHarness(t)
	path := h.initBare("01920000-0000-7000-8000-000000000072")
	base := plumbingCommit(t, h.gitPath, path, plumbingTree(t, h.gitPath, path, ""), "", "base")
	blob := plumbingBlob(t, h.gitPath, path, strings.Repeat("line\n", 60))
	tree := plumbingTree(t, h.gitPath, path,
		"100644 blob "+blob+"\ta.txt\n"+
			"100644 blob "+blob+"\tb.txt\n"+
			"100644 blob "+blob+"\tc.txt\n")
	head := plumbingCommit(t, h.gitPath, path, tree, base, "head")
	request := DiffRequest{RepositoryPath: path, Base: base, Head: head, Limits: DiffLimits{MaxBytes: 700}}

	page, err := h.runner.Diff(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if !page.Truncated || page.TruncationReason != "total_bytes" || page.FileCount != 2 || len(page.Files) != 2 {
		t.Fatalf("page truncation = (%t, %q), file count = %d/%d, want total byte truncation after two entries", page.Truncated, page.TruncationReason, page.FileCount, len(page.Files))
	}
	first, limited := page.Files[0], page.Files[1]
	if first.Path != "a.txt" || first.Truncated || first.Patch == "" ||
		page.TotalBytes != int64(len(first.Patch)) || page.TotalBytes > request.Limits.MaxBytes {
		t.Fatalf("first file = %q, truncated = %t, patch bytes = %d, page bytes = %d", first.Path, first.Truncated, len(first.Patch), page.TotalBytes)
	}
	if limited.Path != "b.txt" || !limited.Truncated || limited.TruncationReason != "total_bytes" || limited.Patch != "" || limited.PatchBytes != 0 {
		t.Fatalf("limited file = %q, truncation = (%t, %q), patch bytes = %d/%d", limited.Path, limited.Truncated, limited.TruncationReason, len(limited.Patch), limited.PatchBytes)
	}
	if page.NextOffset == nil || *page.NextOffset != 2 {
		t.Fatalf("next offset = %v, want 2", page.NextOffset)
	}
	request.Offset = *page.NextOffset
	next, err := h.runner.Diff(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Files) != 1 || next.Files[0].Path != "c.txt" || next.Files[0].Patch == "" || next.NextOffset != nil {
		t.Fatalf("continuation = %+v, want the final file with its patch", next)
	}
}

func plumbingBlob(t *testing.T, gitPath, repositoryPath, content string) string {
	t.Helper()
	command := exec.Command(gitPath, "-C", repositoryPath, "hash-object", "-w", "--stdin")
	command.Stdin = strings.NewReader(content)
	output, err := command.Output()
	if err != nil {
		t.Fatalf("hash-object: %v", err)
	}
	return strings.TrimSpace(string(output))
}

func plumbingTree(t *testing.T, gitPath, repositoryPath, entries string) string {
	t.Helper()
	command := exec.Command(gitPath, "-C", repositoryPath, "mktree")
	command.Stdin = strings.NewReader(entries)
	output, err := command.Output()
	if err != nil {
		t.Fatalf("mktree: %v", err)
	}
	return strings.TrimSpace(string(output))
}

func plumbingCommit(t *testing.T, gitPath, repositoryPath, tree, parent, message string) string {
	t.Helper()
	args := []string{"-C", repositoryPath, "commit-tree", tree, "-m", message}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	command := exec.Command(gitPath, args...)
	command.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
	output, err := command.Output()
	if err != nil {
		t.Fatalf("commit-tree: %v", err)
	}
	return strings.TrimSpace(string(output))
}

func updateRef(t *testing.T, gitPath, repositoryPath, branch, oid string) {
	t.Helper()
	command := exec.Command(gitPath, "-C", repositoryPath, "update-ref", "refs/heads/"+branch, oid)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("update-ref: %v\n%s", err, output)
	}
}

func diffFile(files []DiffFile, path string) *DiffFile {
	for index := range files {
		if files[index].Path == path {
			return &files[index]
		}
	}
	return nil
}
