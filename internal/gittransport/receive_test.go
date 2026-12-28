package gittransport

import (
	"fmt"
	"strings"
	"testing"
)

const zeroID = "0000000000000000000000000000000000000000"
const firstID = "1111111111111111111111111111111111111111"

func pushBody(commands ...string) string {
	var body strings.Builder
	for index, command := range commands {
		payload := command
		if index == 0 {
			payload += "\x00report-status side-band-64k agent=git/2.54.0"
		}
		payload += "\n"
		fmt.Fprintf(&body, "%04x%s", len(payload)+4, payload)
	}
	body.WriteString("0000PACK")
	return body.String()
}

func TestValidateGitRefNameAccepts(t *testing.T) {
	for _, ref := range []string{
		"refs/heads/main",
		"refs/heads/feature/deep/branch",
		"refs/tags/v1.0.0",
		"refs/heads/release-1.0",
		"refs/heads/UPPER",
	} {
		if err := validateGitRefName(ref); err != nil {
			t.Errorf("validateGitRefName(%q): %v", ref, err)
		}
	}
}

func TestValidateRefCommandNamespaces(t *testing.T) {
	for _, test := range []struct {
		ref   string
		valid bool
	}{
		{ref: "refs/heads/main", valid: true},
		{ref: "refs/tags/v1", valid: true},
		{ref: "refs/notes/commits", valid: false},
		{ref: "refs/remotes/origin/main", valid: false},
		{ref: "refs/pull/1/head", valid: false},
		{ref: "refs/stash", valid: false},
		{ref: "HEAD", valid: false},
	} {
		t.Run(test.ref, func(t *testing.T) {
			err := ValidateRefCommand(RefCommand{OldValue: zeroID, NewValue: firstID, Ref: test.ref})
			if test.valid && err != nil {
				t.Errorf("ValidateRefCommand(%q): %v", test.ref, err)
			}
			if !test.valid && err == nil {
				t.Errorf("ValidateRefCommand(%q) accepted the ref", test.ref)
			}
		})
	}
}

func TestReadCommandSectionParsesCapabilitiesAndDeletions(t *testing.T) {
	body := pushBody(
		zeroID+" "+firstID+" refs/heads/main",
		firstID+" "+zeroID+" refs/heads/gone",
	)
	commands, replay, err := ReadCommandSection(strings.NewReader(body))
	if err != nil {
		t.Fatalf("ReadCommandSection: %v", err)
	}
	if len(commands) != 2 {
		t.Fatalf("parsed %d commands, want 2", len(commands))
	}
	if commands[0].Ref != "refs/heads/main" || commands[0].OldValue != zeroID || commands[0].NewValue != firstID {
		t.Errorf("first command = %+v, want the creation of refs/heads/main", commands[0])
	}
	if !commands[1].Deleted() {
		t.Errorf("second command = %+v, want a deletion", commands[1])
	}
	if commands[0].Deleted() {
		t.Error("a creation was reported as a deletion")
	}
	// Only the command section is consumed; the pack is left for Git.
	if string(replay) == body {
		t.Error("the reader consumed the whole body, so Git would receive nothing")
	}
	if !strings.HasPrefix(body, string(replay)) {
		t.Errorf("the replayed bytes are not a prefix of the body:\n%q\n%q", replay, body)
	}
}

func TestIsZeroObjectID(t *testing.T) {
	for _, test := range []struct {
		value string
		want  bool
	}{
		{value: strings.Repeat("0", 40), want: true},
		{value: strings.Repeat("0", 64), want: true},
		{value: strings.Repeat("0", 39), want: false},
		{value: firstID, want: false},
		{value: "", want: false},
		{value: strings.Repeat("0", 39) + "1", want: false},
	} {
		if got := IsZeroObjectID(test.value); got != test.want {
			t.Errorf("IsZeroObjectID(%q) = %t, want %t", test.value, got, test.want)
		}
	}
}

func TestValidObjectID(t *testing.T) {
	for _, test := range []struct {
		value string
		want  bool
	}{
		{value: strings.Repeat("a", 40), want: true},
		{value: strings.Repeat("A", 40), want: true},
		{value: strings.Repeat("0", 64), want: true},
		{value: strings.Repeat("a", 39), want: false},
		{value: strings.Repeat("z", 40), want: false},
		{value: "", want: false},
	} {
		if got := validObjectID(test.value); got != test.want {
			t.Errorf("validObjectID(%q) = %t, want %t", test.value, got, test.want)
		}
	}
}
