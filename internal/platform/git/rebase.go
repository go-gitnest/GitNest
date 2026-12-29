package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrNoRebaseCommits = errors.New("there are no head commits to replay")

// CreateRebaseCommits replays head-only commits oldest first, omitting merge
// commits as in a linear Git rebase. It preserves the source authors, author
// dates and messages, and uses the recorded committer and time for each commit.
// A successful result is a nonempty list from the first replay to the final tip.
// Only objects are written. No refs, worktree, index, or sequencer are needed.
func (r *Runner) CreateRebaseCommits(ctx context.Context, req MergeCommitRequest) ([]string, error) {
	if !validCommitIdentity(req.Committer) || req.Time.IsZero() {
		return nil, ErrInvalidArgument
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := r.prepareMergeObjects(ctx, req); err != nil {
		return nil, err
	}
	expectedTree, err := r.mergeTree(ctx, req.RepositoryPath, req.BaseOID, req.HeadOID, false)
	if err != nil {
		return nil, err
	}
	commits, err := r.readRebaseCommits(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(commits) == 0 {
		return nil, ErrNoRebaseCommits
	}

	var baseTree bytes.Buffer
	_, err = r.Run(ctx, Request{
		Service: ServiceRevParse, RepositoryPath: req.RepositoryPath,
		Options: []string{"--verify", "--end-of-options"}, ServiceArgs: []string{req.BaseOID + "^{tree}"},
		Environment: map[string]string{"GIT_NO_REPLACE_OBJECTS": "1"},
		Stdout:      &baseTree, Limits: Limits{Timeout: 10 * time.Second, MaxCapturedBytes: 128},
	})
	if err != nil {
		return nil, fmt.Errorf("read rebase base tree: %w", err)
	}
	tip, tree := req.BaseOID, strings.TrimSpace(baseTree.String())
	if !mergeObjectID(tree) {
		return nil, errors.New("Git returned an invalid rebase base tree ID")
	}
	replayed := make([]string, 0, len(commits))
	for _, src := range commits {
		ours := tip
		if src.parent != tip {
			// Give the current tree a temporary parent equal to the source's
			// parent so merge-tree applies this commit's change by three-way
			// merge. For a source root the merge base is the empty tree.
			// This also works on Git versions without merge-tree --merge-base.
			temp := req
			temp.Author, temp.Message = req.Committer, "GitNest temporary rebase commit\n"
			var parents []string
			if src.parent != "" {
				parents = []string{src.parent}
			}
			ours, err = r.writeMergeCommit(ctx, temp, tree, req.Time.UTC().Format(time.RFC3339), parents...)
			if err != nil {
				return nil, err
			}
		}
		tree, err = r.mergeTree(ctx, req.RepositoryPath, ours, src.oid, src.parent == "")
		if err != nil {
			return nil, err
		}
		req.Author, req.Message = src.author, src.message
		tip, err = r.writeMergeCommit(ctx, req, tree, src.authorDate, tip)
		if err != nil {
			return nil, err
		}
		replayed = append(replayed, tip)
	}
	// A linear replay can lose changes introduced by a source merge commit,
	// or make a different rename decision. Only publish the merged tree.
	if tree != expectedTree {
		return nil, fmt.Errorf("linear replay differs from the merge tree: %w", ErrMergeConflict)
	}
	return replayed, nil
}

type rebaseCommit struct {
	oid, parent string
	author      CommitIdentity
	authorDate  string
	message     string
}

func (r *Runner) readRebaseCommits(ctx context.Context, req MergeCommitRequest) ([]rebaseCommit, error) {
	var log bytes.Buffer
	_, err := r.Run(ctx, Request{
		Service: ServiceLog, RepositoryPath: req.RepositoryPath,
		Options: []string{"--reverse", "--topo-order", "--no-merges", "--no-notes", "--no-show-signature",
			"--no-use-mailmap", "--encoding=UTF-8", "--date=raw", "-z", "--format=%H%x00%P%x00%an%x00%ae%x00%ad%x00%B"},
		ServiceArgs: []string{req.BaseOID + ".." + req.HeadOID},
		Environment: map[string]string{"GIT_NO_REPLACE_OBJECTS": "1"},
		Stdout:      &log, Limits: Limits{Timeout: 20 * time.Second, MaxCapturedBytes: 8 << 20},
	})
	if err != nil {
		return nil, fmt.Errorf("read rebase commits: %w", err)
	}
	if log.Len() == 0 {
		return nil, nil
	}
	const fieldsPerCommit = 6
	output, terminated := strings.CutSuffix(log.String(), "\x00")
	fields := strings.Split(output, "\x00")
	if !terminated || len(fields)%fieldsPerCommit != 0 {
		return nil, errors.New("Git returned invalid replay metadata")
	}
	commits := make([]rebaseCommit, 0, len(fields)/fieldsPerCommit)
	for i := 0; i < len(fields); i += fieldsPerCommit {
		commit := rebaseCommit{
			oid: fields[i], parent: fields[i+1],
			author:     CommitIdentity{Name: fields[i+2], Email: fields[i+3]},
			authorDate: "@" + fields[i+4], message: fields[i+5],
		}
		if !mergeObjectID(commit.oid) || (commit.parent != "" && !mergeObjectID(commit.parent)) ||
			!validCommitIdentity(commit.author) {
			return nil, errors.New("Git returned invalid replay metadata")
		}
		commits = append(commits, commit)
	}
	return commits, nil
}
