package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestParseSSHKeyAcceptsASingleOpenSSHKey(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	parsed, err := parseSSHKey("  " + line + " machine name\r\n")
	if err != nil || parsed.Type() != ssh.KeyAlgoED25519 || ssh.FingerprintSHA256(parsed) != ssh.FingerprintSHA256(key) {
		t.Fatalf("could not parse the submitted public key: %v", err)
	}

	for _, invalid := range []string{
		"", "ssh-ed25519 invalid-base64!", strings.Replace(line, "ssh-ed25519", "ssh-rsa", 1),
		"restrict " + line, "# comment\n" + line, line + "\n" + line, line + "\r" + line, line + "\x00",
		"-----BEGIN OPENSSH PRIVATE KEY-----\nsecret\n-----END OPENSSH PRIVATE KEY-----",
		line + " " + strings.Repeat("a", maxSSHKeyBytes),
	} {
		if _, err := parseSSHKey(invalid); !errors.Is(err, ErrInvalidSSHKey) {
			t.Fatalf("expected invalid SSH key error, got %v", err)
		}
	}
}
