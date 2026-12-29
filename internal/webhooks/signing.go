package webhooks

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
)

// Sign returns the headers for the exact bytes that will be transmitted.
func Sign(body, secret []byte, includeSHA1 bool) map[string]string {
	result := map[string]string{
		"X-Hub-Signature-256": "sha256=" + digest(sha256.New, body, secret),
	}
	if includeSHA1 {
		result["X-Hub-Signature"] = "sha1=" + digest(sha1.New, body, secret)
	}
	return result
}

// SignPayload is the descriptive alias used by transport adapters.
func SignPayload(body, secret []byte, includeSHA1 bool) map[string]string {
	return Sign(body, secret, includeSHA1)
}

func digest(newHash func() hash.Hash, body, secret []byte) string {
	digest := hmac.New(newHash, secret)
	_, _ = digest.Write(body)
	return hex.EncodeToString(digest.Sum(nil))
}

// Verify accepts the required SHA-256 signature. SHA-1 is accepted only when
// the caller explicitly enables compatibility and no SHA-256 signature was
// supplied. Comparison is constant time.
func Verify(body, secret []byte, signature256, signature1 string, allowSHA1 bool) error {
	if verifyOne(body, secret, signature256, "sha256", sha256.New) {
		return nil
	}
	if allowSHA1 && signature256 == "" && verifyOne(body, secret, signature1, "sha1", sha1.New) {
		return nil
	}
	return errors.New("webhook signature does not match")
}

// VerifySignature is the descriptive alias used by receiver tests and API
// documentation examples.
func VerifySignature(body, secret []byte, signature256, signature1 string, allowSHA1 bool) error {
	return Verify(body, secret, signature256, signature1, allowSHA1)
}

func verifyOne(body, secret []byte, value, prefix string, newHash func() hash.Hash) bool {
	wantPrefix := prefix + "="
	if len(value) <= len(wantPrefix) || value[:len(wantPrefix)] != wantPrefix {
		return false
	}
	want, err := hex.DecodeString(value[len(wantPrefix):])
	if err != nil {
		return false
	}
	digest := hmac.New(newHash, secret)
	_, _ = digest.Write(body)
	return hmac.Equal(want, digest.Sum(nil))
}
