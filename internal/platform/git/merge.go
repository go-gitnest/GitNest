package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	ErrMergeConflict = errors.New("the branches have merge conflicts")
	ErrRefChanged    = errors.New("a branch ref no longer has the expected object ID")
)

// MergeConflictError carries the paths reported by Git's merge machinery.
type MergeConflictError struct {
	Paths []string
}

func (e *MergeConflictError) Error() string { return ErrMergeConflict.Error() }
func (e *MergeConflictError) Unwrap() error { return ErrMergeConflict }

// RefChangedError identifies which expected branch value failed verification.
type RefChangedError struct {
	Head bool
}

func (e *RefChangedError) Error() string { return ErrRefChanged.Error() }
func (e *RefChangedError) Unwrap() error { return ErrRefChanged }

// CommitIdentity is a server-selected author or committer identity.
type CommitIdentity struct {
	Name  string
	Email string
}

type MergeCommitRequest struct {
	RepositoryPath     string
	HeadRepositoryPath string
	BaseOID            string
	HeadOID            string
	Author             CommitIdentity
	Committer          CommitIdentity
	Time               time.Time
	Message            string
}

// CreateMergeCommit writes a two-parent commit without updating any ref.
// The parents are the base followed by the head.
func (r *Runner) CreateMergeCommit(ctx context.Context, req MergeCommitRequest) (string, error) {
	return r.createMergedTreeCommit(ctx, req, req.BaseOID, req.HeadOID)
}

// CreateSquashCommit writes the same merged tree with only the base as parent.
// Both identities, the timestamp and the composed message come from the caller.
func (r *Runner) CreateSquashCommit(ctx context.Context, req MergeCommitRequest) (string, error) {
	return r.createMergedTreeCommit(ctx, req, req.BaseOID)
}

func (r *Runner) createMergedTreeCommit(ctx context.Context, req MergeCommitRequest, parents ...string) (string, error) {
	if !validCommitIdentity(req.Author) || !validCommitIdentity(req.Committer) ||
		req.Time.IsZero() || strings.ContainsRune(req.Message, 0) {
		return "", ErrInvalidArgument
	}
	if err := r.prepareMergeObjects(ctx, req); err != nil {
		return "", err
	}
	tree, err := r.mergeTree(ctx, req.RepositoryPath, req.BaseOID, req.HeadOID, false)
	if err != nil {
		return "", err
	}
	return r.writeMergeCommit(ctx, req, tree, req.Time.UTC().Format(time.RFC3339), parents...)
}

func (r *Runner) prepareMergeObjects(ctx context.Context, req MergeCommitRequest) error {
	if !mergeObjectID(req.BaseOID) || !mergeObjectID(req.HeadOID) || req.BaseOID == req.HeadOID {
		return ErrInvalidArgument
	}
	if err := r.checkRepositoryPath(req.RepositoryPath); err != nil {
		return err
	}
	if req.HeadRepositoryPath != req.RepositoryPath {
		return r.copyMergeHead(ctx, req)
	}
	return nil
}

func (r *Runner) mergeTree(ctx context.Context, repositoryPath, baseOID, headOID string, allowUnrelated bool) (string, error) {
	options := []string{"--write-tree", "--no-messages", "--name-only", "-z"}
	if allowUnrelated {
		options = append(options, "--allow-unrelated-histories")
	}
	var tree bytes.Buffer
	result, err := r.run(ctx, Request{
		Service: "merge-tree", RepositoryPath: repositoryPath,
		Options:     options,
		ServiceArgs: []string{baseOID, headOID},
		Environment: map[string]string{"GIT_NO_REPLACE_OBJECTS": "1"},
		Stdout:      &tree,
		Limits:      Limits{Timeout: 30 * time.Second, MaxCapturedBytes: 1 << 20},
	}, true)
	treeOID, paths, terminated := strings.Cut(tree.String(), "\x00")
	if result.ExitCode == 1 && !result.TimedOut && !result.Cancelled {
		conflict := &MergeConflictError{}
		if paths != "" && strings.HasSuffix(paths, "\x00") && !errors.Is(err, ErrOutputLimit) {
			conflict.Paths = strings.Split(strings.TrimSuffix(paths, "\x00"), "\x00")
		}
		return "", conflict
	}
	if err != nil {
		return "", fmt.Errorf("compute merge tree: %w", err)
	}
	if !terminated || paths != "" || !mergeObjectID(treeOID) {
		return "", errors.New("Git returned an invalid merge tree ID")
	}

	return treeOID, nil
}

func (r *Runner) writeMergeCommit(ctx context.Context, req MergeCommitRequest, treeOID, authorDate string, parents ...string) (string, error) {
	options := []string{"--no-gpg-sign", treeOID}
	for _, parent := range parents {
		options = append(options, "-p", parent)
	}
	var commit bytes.Buffer
	_, err := r.run(ctx, Request{
		Service: "commit-tree", RepositoryPath: req.RepositoryPath,
		Options: options,
		// The parent flags are server-selected. The message travels on stdin.
		Stdin:  strings.NewReader(req.Message),
		Stdout: &commit,
		Environment: map[string]string{
			"GIT_AUTHOR_NAME": req.Author.Name, "GIT_AUTHOR_EMAIL": req.Author.Email,
			"GIT_COMMITTER_NAME": req.Committer.Name, "GIT_COMMITTER_EMAIL": req.Committer.Email,
			"GIT_AUTHOR_DATE": authorDate, "GIT_COMMITTER_DATE": req.Time.UTC().Format(time.RFC3339),
			"GIT_NO_REPLACE_OBJECTS": "1",
		},
		Limits: Limits{Timeout: 10 * time.Second, MaxCapturedBytes: 128},
	}, true)
	if err != nil {
		return "", fmt.Errorf("create merge commit: %w", err)
	}
	oid := strings.TrimSpace(commit.String())
	if !mergeObjectID(oid) {
		return "", errors.New("Git returned an invalid merge commit ID")
	}
	return oid, nil
}

type MergeRefUpdate struct {
	RepositoryPath     string
	HeadRepositoryPath string
	BaseRef            string
	BaseOID            string
	HeadRef            string
	HeadOID            string
	MergeOID           string
}

const mergeRefTimeout = 10 * time.Second

// UpdateMergeRef publishes to the target using the old base OID. The head is
// verified in the same transaction, or locked in its fork during the update.
func (r *Runner) UpdateMergeRef(ctx context.Context, update MergeRefUpdate) error {
	if !mergeBranchRef(update.BaseRef) || !mergeBranchRef(update.HeadRef) ||
		!mergeObjectID(update.BaseOID) || !mergeObjectID(update.HeadOID) || !mergeObjectID(update.MergeOID) {
		return ErrInvalidArgument
	}
	sameRepository := update.HeadRepositoryPath == update.RepositoryPath
	if sameRepository && update.HeadRef == update.BaseRef {
		return ErrInvalidArgument
	}
	if err := r.refuseSymbolicMergeRef(ctx, update.RepositoryPath, update.BaseRef, false, false); err != nil {
		return err
	}
	setBase := fmt.Sprintf("option no-deref\nupdate %s %s %s\n", update.BaseRef, update.MergeOID, update.BaseOID)
	verifyHead := fmt.Sprintf("option no-deref\nverify %s %s\n", update.HeadRef, update.HeadOID)
	if sameRepository {
		if err := r.refuseSymbolicMergeRef(ctx, update.RepositoryPath, update.HeadRef, true, false); err != nil {
			return err
		}
		result, err := r.runRefUpdate(ctx, update.RepositoryPath, strings.NewReader(verifyHead+setBase), nil, mergeRefTimeout, false)
		if err != nil {
			return mergeRefUpdateError(result, err, update.BaseRef, update.HeadRef)
		}
		return nil
	}
	return r.updateMergeFromFork(ctx, update, verifyHead, setBase)
}

func (r *Runner) refuseSymbolicMergeRef(ctx context.Context, path, ref string, head, slotHeld bool) error {
	var output bytes.Buffer
	_, err := r.runCommand(ctx, Request{
		Service: ServiceForEachRef, RepositoryPath: path,
		Options:     []string{"--count=1", "--format=%(refname) %(symref)"},
		ServiceArgs: []string{ref},
		Stdout:      &output,
		Limits:      Limits{Timeout: mergeRefTimeout, MaxCapturedBytes: 2048},
	}, true, slotHeld)
	if err != nil {
		return fmt.Errorf("verify merge branch: %w", err)
	}
	if target, found := strings.CutPrefix(strings.TrimSuffix(output.String(), "\n"), ref+" "); found && target != "" {
		return &RefChangedError{Head: head}
	}
	return nil
}

func (r *Runner) runRefUpdate(ctx context.Context, path string, input io.Reader, output io.Writer, timeout time.Duration, slotHeld bool) (Result, error) {
	return r.runCommand(ctx, Request{
		Service: "update-ref", RepositoryPath: path,
		Config:  []string{"core.hooksPath=" + os.DevNull},
		Options: []string{"--stdin"},
		Stdin:   input,
		Stdout:  output,
		Limits:  Limits{Timeout: timeout, MaxCapturedBytes: 128},
	}, true, slotHeld)
}

func mergeRefUpdateError(result Result, err error, baseRef, headRef string) error {
	if !result.Cancelled && !result.TimedOut && result.ExitCode != 0 {
		for _, line := range strings.Split(result.StderrTail, "\n") {
			line = strings.TrimPrefix(line, "fatal: ")
			line = strings.TrimPrefix(line, "prepare: ")
			if !strings.Contains(line, " but expected ") && !strings.Contains(line, "unable to resolve reference ") &&
				!strings.Contains(line, "reference is missing") {
				continue
			}
			switch {
			case headRef != "" && strings.HasPrefix(line, "cannot lock ref '"+headRef+"': "):
				return &RefChangedError{Head: true}
			case baseRef != "" && strings.HasPrefix(line, "cannot lock ref '"+baseRef+"': "):
				return &RefChangedError{}
			}
		}
	}
	return fmt.Errorf("update merge target: %w", err)
}

func (r *Runner) updateMergeFromFork(ctx context.Context, update MergeRefUpdate, verifyHead, setBase string) error {
	// One admitted operation holds a verify-only child in the fork while
	// running short-lived commands. This also works with a one-slot runner.
	if err := r.acquireSlot(); err != nil {
		return err
	}
	defer func() { <-r.slots }()

	input, write, err := os.Pipe()
	if err != nil {
		return err
	}
	defer input.Close()
	defer write.Close()
	if _, err := io.WriteString(write, "start\n"+verifyHead+"prepare\n"); err != nil {
		return err
	}
	ready := make(chan struct{})
	output := &preparedRefOutput{ready: ready}
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(ctx, mergeRefTimeout)
	defer cancel()
	go func() {
		// Keep the head locked until the target update returns, even if the
		// caller cancels. EOF aborts the verify-only transaction.
		result, err := r.runRefUpdate(context.WithoutCancel(ctx), update.HeadRepositoryPath, input, output, 2*mergeRefTimeout, true)
		if err != nil {
			err = mergeRefUpdateError(result, err, "", update.HeadRef)
		}
		done <- err
	}()
	select {
	case <-ready:
		err = r.refuseSymbolicMergeRef(ctx, update.HeadRepositoryPath, update.HeadRef, true, true)
		if err == nil {
			var result Result
			result, err = r.runRefUpdate(ctx, update.RepositoryPath, strings.NewReader(setBase), nil, mergeRefTimeout, true)
			if err != nil {
				err = mergeRefUpdateError(result, err, update.BaseRef, "")
			}
		}
	case err = <-done:
		if err == nil {
			err = errors.New("Git exited before holding the merge head for verification")
		}
		return err
	case <-ctx.Done():
		err = ctx.Err()
	}
	_ = write.Close()
	lockErr := <-done
	if err != nil {
		return err
	}
	return lockErr
}

type preparedRefOutput struct {
	bytes.Buffer
	ready chan struct{}
}

func (o *preparedRefOutput) Write(data []byte) (int, error) {
	count, err := o.Buffer.Write(data)
	if o.ready != nil && bytes.Contains(o.Bytes(), []byte("prepare: ok\n")) {
		close(o.ready)
		o.ready = nil
	}
	return count, err
}

// MergeCommitReachable checks whether a recorded merge commit is in the
// target's current history, including when further commits have been pushed.
func (r *Runner) MergeCommitReachable(ctx context.Context, path, targetOID, mergeOID string) (bool, error) {
	if !mergeObjectID(targetOID) || !mergeObjectID(mergeOID) {
		return false, ErrInvalidArgument
	}
	if targetOID == mergeOID {
		return true, nil
	}
	result, err := r.Run(ctx, Request{
		Service: ServiceMergeBase, RepositoryPath: path,
		Options:     []string{"--is-ancestor"},
		ServiceArgs: []string{mergeOID, targetOID},
		Environment: map[string]string{"GIT_NO_REPLACE_OBJECTS": "1"},
		Limits:      Limits{Timeout: 10 * time.Second, MaxCapturedBytes: 128},
	})
	if result.ExitCode == 1 && !result.Cancelled && !result.TimedOut {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check merge commit reachability: %w", err)
	}
	return true, nil
}

func mergeBranchRef(ref string) bool {
	if !strings.HasPrefix(ref, "refs/heads/") || strings.ContainsAny(ref, "~^@") || ValidateRevision(ref) != nil {
		return false
	}
	for _, component := range strings.Split(ref, "/") {
		if strings.HasPrefix(component, ".") || strings.HasSuffix(component, ".lock") {
			return false
		}
	}
	return !strings.HasSuffix(ref, ".")
}

func (r *Runner) copyMergeHead(ctx context.Context, req MergeCommitRequest) error {
	if err := r.checkRepositoryPath(req.HeadRepositoryPath); err != nil {
		return err
	}
	headPath, err := filepath.Abs(req.HeadRepositoryPath)
	if err != nil {
		return err
	}
	// Fetch the exact object graph into the base. The merge must remain
	// readable if the fork is removed, so transient alternates are insufficient.
	_, err = r.run(ctx, Request{
		Service: "fetch", RepositoryPath: req.RepositoryPath,
		Config: []string{"protocol.allow=never", "protocol.file.allow=always", "core.hooksPath=" + os.DevNull},
		Options: []string{"--no-tags", "--no-write-fetch-head", "--no-auto-maintenance",
			"--no-recurse-submodules", "--no-prune", "--refmap="},
		ServiceArgs: []string{headPath, req.HeadOID},
		Environment: map[string]string{"GIT_NO_REPLACE_OBJECTS": "1"},
		Limits:      Limits{Timeout: 30 * time.Second, MaxCapturedBytes: 1024},
	}, true)
	if err != nil {
		return fmt.Errorf("copy merge head objects: %w", err)
	}
	return nil
}

func validCommitIdentity(id CommitIdentity) bool {
	return strings.TrimSpace(id.Name) != "" && strings.TrimSpace(id.Email) != "" &&
		!strings.ContainsAny(id.Name, "<>\r\n\x00") && !strings.ContainsAny(id.Email, "<>\r\n\x00")
}

func mergeObjectID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for _, c := range oid {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return strings.Trim(oid, "0") != ""
}
