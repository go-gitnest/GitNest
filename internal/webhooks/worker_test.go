package webhooks

import (
	"bytes"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/webhooks/event"
)

func TestSecretCipherNeverStoresPlaintext(t *testing.T) {
	cipher, err := NewSecretCipher([]byte("instance secret key"))
	if err != nil {
		t.Fatal(err)
	}
	encoded := cipher.encrypt("hook-1", "a signing secret that must not be logged")
	if bytes.Contains(encoded, []byte("signing secret")) {
		t.Fatal("ciphertext contains the signing secret")
	}
	plain, err := cipher.decrypt("hook-1", encoded)
	if err != nil || string(plain) != "a signing secret that must not be logged" {
		t.Fatalf("decrypt = %q, %v", plain, err)
	}
	if _, err := cipher.decrypt("hook-2", encoded); err == nil {
		t.Fatal("ciphertext was not bound to its subscription")
	}
}

func TestRetryPolicyDoublesWithEqualJitterAndIsBounded(t *testing.T) {
	policy := RetryPolicy{MaxAttempts: 6, BaseDelay: time.Second, MaxDelay: 4 * time.Second}
	if got := policy.delay(1, 0); got != 500*time.Millisecond {
		t.Fatalf("first delay = %s", got)
	}
	if got := policy.delay(2, 1); got != 2*time.Second {
		t.Fatalf("second delay = %s", got)
	}
	if got := policy.delay(8, 1); got != 4*time.Second {
		t.Fatalf("bounded delay = %s", got)
	}
}

func TestResponsePrefixRedactsCredentialsAndBoundsText(t *testing.T) {
	secret := []byte("secret-value")
	response := []byte("token=secret-value " + string(bytes.Repeat([]byte("x"), 3000)))
	prefix := responsePrefix(response, secret, Sign([]byte("body"), secret, true))
	if len(prefix) > responseLimit || bytes.Contains([]byte(prefix), secret) {
		t.Fatalf("unsafe response prefix: len=%d body=%q", len(prefix), prefix)
	}
}

func TestCatalogueContainsEveryPhaseFourEvent(t *testing.T) {
	want := []string{event.EventRepository, event.EventPush, event.EventBranch, event.EventTag,
		event.EventIssue, event.EventIssueComment, event.EventPullRequest, event.EventPullRequestReview,
		event.EventRelease, event.EventPackage, event.EventWorkflowRun, event.EventDeploymentStatus,
		event.EventMember, event.EventTeam, event.EventInstallation, event.EventInstallationRepositories}
	for _, name := range want {
		if _, ok := event.DefinitionForInternal(name); !ok {
			t.Errorf("catalogue omitted %q", name)
		}
	}
}
