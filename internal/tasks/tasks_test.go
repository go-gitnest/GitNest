package tasks

import (
	"errors"
	"testing"
)

func TestOnlyRenderedCheckboxesChange(t *testing.T) {
	body := "~~~\n- [ ] example\n~~~\n\n1.   [X] first\r\n"
	updated, p, err := Toggle(body, 0)
	if err != nil || p.Total != 1 || p.Completed != 0 || updated != "~~~\n- [ ] example\n~~~\n\n1.   [ ] first\r\n" {
		t.Fatalf("toggle %q %+v %v", updated, p, err)
	}
}

func TestProgressAndToggle(t *testing.T) {
	body := "intro\n- [ ] first\n  * [x] second\n"
	if got := Parse(body); got.Total != 2 || got.Completed != 1 || got.Percent() != 50 {
		t.Fatalf("progress = %+v", got)
	}
	updated, got, err := Toggle(body, 0)
	if err != nil || got.Completed != 2 || updated == body {
		t.Fatalf("toggle = %q %+v %v", updated, got, err)
	}
	updated, _, err = Toggle(updated, 1)
	if err != nil || Parse(updated).Completed != 1 {
		t.Fatalf("untoggle = %q %v", updated, err)
	}
	if _, _, err := Toggle(body, 2); !errors.Is(err, ErrInvalidTask) {
		t.Fatalf("missing task = %v", err)
	}
}
