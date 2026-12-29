package webhooks

import (
	"strings"
	"testing"

	"github.com/go-gitnest/GitNest/internal/webhooks/event"
)

func TestSignAndVerifyUsesRawBodyAndConstantTimeComparison(t *testing.T) {
	body := []byte(`{"action":"opened","repository":{"id":42}}`)
	secret := []byte("test webhook secret")
	headers := Sign(body, secret, true)
	if !strings.HasPrefix(headers["X-Hub-Signature-256"], "sha256=") {
		t.Fatalf("missing SHA-256 signature: %#v", headers)
	}
	if Verify(body, secret, headers["X-Hub-Signature-256"], headers["X-Hub-Signature"], true) != nil {
		t.Fatal("the sample signature did not verify")
	}
	if Verify([]byte(`{"action":"closed","repository":{"id":42}}`), secret,
		headers["X-Hub-Signature-256"], headers["X-Hub-Signature"], true) == nil {
		t.Fatal("a changed raw body verified")
	}
	if Verify(body, secret, "", headers["X-Hub-Signature"], false) == nil {
		t.Fatal("SHA-1 compatibility was enabled without an explicit flag")
	}
	if Verify(body, secret, "", headers["X-Hub-Signature"], true) != nil {
		t.Fatal("the explicit SHA-1 compatibility signature did not verify")
	}
}

func TestUnknownEventIsRejected(t *testing.T) {
	if err := event.ValidateEventNames([]string{"issue", "future_event"}); err == nil {
		t.Fatal("unknown event was accepted")
	}
}
