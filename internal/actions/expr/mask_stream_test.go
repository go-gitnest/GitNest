package expr

import (
	"bytes"
	"encoding/base64"
	"testing"
)

func TestMaskerStreamMasksFormsAcrossWrites(t *testing.T) {
	const secret = "cross-write-credential"
	encoded := base64.StdEncoding.EncodeToString([]byte(secret))
	masker := NewMasker(secret)
	var stored bytes.Buffer
	writer := masker.Writer(&stored)
	for _, fragment := range []string{"plain: cross-", "write-credential\nbase64: ", encoded[:8], encoded[8:] + "\n"} {
		if _, err := writer.Write([]byte(fragment)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if got, want := stored.String(), "plain: ***\nbase64: ***\n"; got != want {
		t.Fatalf("masked stream %q, want %q", got, want)
	}
}
