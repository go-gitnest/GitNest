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
