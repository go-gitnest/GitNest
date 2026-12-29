package git

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func TestUpdateRefs(t *testing.T) {
	h := newHarness(t)
	path := h.initBare("01920000-0000-7000-8000-000000000073")
	tree := plumbingTree(t, h.gitPath, path, "")
	first := plumbingCommit(t, h.gitPath, path, tree, "", "first")
	second := plumbingCommit(t, h.gitPath, path, tree, first, "second")
	third := plumbingCommit(t, h.gitPath, path, tree, second, "third")
	updateRef(t, h.gitPath, path, "main", first)
	updateRef(t, h.gitPath, path, "release", second)

	updates := []RefUpdate{
		{Ref: "refs/heads/main", OldOID: first, NewOID: second},
		{Ref: "refs/heads/release", OldOID: first, NewOID: third},
	}
	// If the refs are updated individually, the matching first ref moves
	// before the stale expected-old check on the second ref fails.
	err := h.runner.UpdateRefs(t.Context(), path, updates)
	var changed *RefChangedError
	if !errors.As(err, &changed) || changed.Ref != updates[1].Ref {
		t.Fatalf("stale transaction = %v, want a changed release ref", err)
	}
	h.assertRef(path, updates[0].Ref, first)
	h.assertRef(path, updates[1].Ref, second)

	updates[1].OldOID = second
	if err := h.runner.UpdateRefs(t.Context(), path, updates); err != nil {
		t.Fatal(err)
	}
	h.assertRef(path, updates[0].Ref, second)
	h.assertRef(path, updates[1].Ref, third)
}

func TestCompareAndSwapRef(t *testing.T) {
	h := newHarness(t)
	path := h.initBare("01920000-0000-7000-8000-000000000074")
	old := h.seedCommit(path, "main")
	tree := plumbingTree(t, h.gitPath, path, "")
	next := plumbingCommit(t, h.gitPath, path, tree, old, "next")
	update := RefUpdate{Ref: "refs/heads/main", OldOID: old, NewOID: next}
	if err := h.runner.CompareAndSwapRef(t.Context(), path, update); err != nil {
		t.Fatal(err)
	}
	h.assertRef(path, update.Ref, next)

	update.NewOID = old
	if err := h.runner.CompareAndSwapRef(t.Context(), path, update); !errors.Is(err, ErrRefChanged) {
		t.Fatalf("stale compare-and-swap = %v, want %v", err, ErrRefChanged)
	}
	h.assertRef(path, update.Ref, next)
}

func (h *harness) assertRef(path, ref, want string) {
	h.t.Helper()
	cmd := exec.CommandContext(h.t.Context(), h.gitPath, "-C", path, "rev-parse", "--verify", ref)
	cmd.Env = Environment(nil)
	output, err := cmd.Output()
	if err != nil {
		h.t.Fatal(err)
	}
	if got := strings.TrimSpace(string(output)); got != want {
		h.t.Fatalf("%s = %s, want %s", ref, got, want)
	}
}
