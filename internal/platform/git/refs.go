package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

var ErrRefChanged = errors.New("a ref no longer has the expected object ID")

// RefChangedError identifies which ref failed its expected-old check.
type RefChangedError struct {
	Ref  string
	Head bool // Set by UpdateMergeRef when the source branch moved.
}

func (e *RefChangedError) Error() string { return ErrRefChanged.Error() }
func (e *RefChangedError) Unwrap() error { return ErrRefChanged }

// RefUpdate matches an existing direct ref against OldOID. An empty NewOID
// verifies the ref without changing it. Object IDs must be full and nonzero.
type RefUpdate struct {
	Ref    string
	OldOID string
	NewOID string
}

const refUpdateTimeout = 10 * time.Second

// CompareAndSwapRef moves a single ref if it still has the expected old OID.
func (r *Runner) CompareAndSwapRef(ctx context.Context, path string, update RefUpdate) error {
	if !mergeObjectID(update.NewOID) {
		return ErrInvalidArgument
	}
	return r.UpdateRefs(ctx, path, []RefUpdate{update})
}

// UpdateRefs applies the updates in one Git transaction. If any expected-old
// check fails, no ref is changed.
func (r *Runner) UpdateRefs(ctx context.Context, path string, updates []RefUpdate) error {
	return r.updateRefs(ctx, path, updates, false)
}

func (r *Runner) updateRefs(ctx context.Context, path string, updates []RefUpdate, slotHeld bool) error {
	if len(updates) == 0 {
		return ErrInvalidArgument
	}
	var commands strings.Builder
	commands.WriteString("start\n")
	for _, update := range updates {
		if !validUpdateRef(update.Ref) || !mergeObjectID(update.OldOID) ||
			(update.NewOID != "" && !mergeObjectID(update.NewOID)) {
			return ErrInvalidArgument
		}
		commands.WriteString(refUpdateCommand(update))
	}
	commands.WriteString("prepare\ncommit\n")
	for _, update := range updates {
		if err := r.refuseSymbolicRef(ctx, path, update.Ref, slotHeld); err != nil {
			return err
		}
	}
	result, err := r.runRefUpdate(ctx, path, strings.NewReader(commands.String()), nil, refUpdateTimeout, slotHeld)
	return refUpdateError(result, err)
}

func refUpdateCommand(update RefUpdate) string {
	if update.NewOID == "" {
		return fmt.Sprintf("option no-deref\nverify %s %s\n", update.Ref, update.OldOID)
	}
	return fmt.Sprintf("option no-deref\nupdate %s %s %s\n", update.Ref, update.NewOID, update.OldOID)
}

func (r *Runner) refuseSymbolicRef(ctx context.Context, path, ref string, slotHeld bool) error {
	var output bytes.Buffer
	_, err := r.runCommand(ctx, Request{
		Service: ServiceForEachRef, RepositoryPath: path,
		Options:     []string{"--count=1", "--format=%(refname) %(symref)"},
		ServiceArgs: []string{ref},
		Stdout:      &output,
		Limits:      Limits{Timeout: refUpdateTimeout, MaxCapturedBytes: 2048},
	}, true, slotHeld)
	if err != nil {
		return fmt.Errorf("verify ref: %w", err)
	}
	if target, found := strings.CutPrefix(strings.TrimSuffix(output.String(), "\n"), ref+" "); found && target != "" {
		return &RefChangedError{Ref: ref}
	}
	return nil
}

func (r *Runner) runRefUpdate(ctx context.Context, path string, input io.Reader, output io.Writer, timeout time.Duration, slotHeld bool) (Result, error) {
	if output == nil {
		output = io.Discard
	}
	return r.runCommand(ctx, Request{
		Service: "update-ref", RepositoryPath: path,
		Config:  []string{"core.hooksPath=" + os.DevNull},
		Options: []string{"--stdin"},
		Stdin:   input,
		Stdout:  output,
		Limits:  Limits{Timeout: timeout, MaxCapturedBytes: 128},
	}, true, slotHeld)
}

func refUpdateError(result Result, err error) error {
	if err == nil {
		return nil
	}
	if !result.Cancelled && !result.TimedOut && result.ExitCode != 0 {
		for _, line := range strings.Split(result.StderrTail, "\n") {
			line = strings.TrimPrefix(line, "fatal: ")
			line = strings.TrimPrefix(line, "prepare: ")
			message, ok := strings.CutPrefix(line, "cannot lock ref '")
			if !ok {
				continue
			}
			ref, reason, ok := strings.Cut(message, "': ")
			if ok && (strings.Contains(reason, " but expected ") || strings.Contains(reason, "unable to resolve reference ") ||
				strings.Contains(reason, "reference is missing")) {
				return &RefChangedError{Ref: ref}
			}
		}
	}
	return fmt.Errorf("update refs: %w", err)
}

func validUpdateRef(ref string) bool {
	if !strings.HasPrefix(ref, "refs/") || strings.ContainsAny(ref, "~^@") || ValidateRevision(ref) != nil {
		return false
	}
	for _, component := range strings.Split(ref, "/") {
		if strings.HasPrefix(component, ".") || strings.HasSuffix(component, ".lock") {
			return false
		}
	}
	return !strings.HasSuffix(ref, ".")
}
