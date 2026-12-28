package identity_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

func TestSSHKeyPersistenceAndRevocation(t *testing.T) {
	store, db := migratedStore(t)
	ctx := t.Context()
	owner, err := store.CreateInitialAdmin(ctx, admin("key-owner"))
	if err != nil {
		t.Fatal(err)
	}
	other := identity.User{ID: uuid.NewString()}
	if _, err := db.ExecContext(ctx, `INSERT INTO users (id, username, username_folded, email, password_hash)
		SELECT $1, 'other', 'other', 'other@example.invalid', password_hash FROM users WHERE id = $2`, other.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	canonical := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	service := identity.NewSSHKeyService(store)
	request := audit.RequestContext{}

	// The unique constraint decides concurrent duplicates. Both submissions
	// have the same key bytes regardless of the pasted comment.
	type registration struct {
		key identity.SSHKey
		err error
	}
	registrations := make(chan registration, 2)
	for _, comment := range []string{" desktop", " laptop"} {
		go func() {
			key, err := service.Register(ctx, owner, " Work ", canonical+comment, request)
			registrations <- registration{key, err}
		}()
	}
	var created identity.SSHKey
	duplicates := 0
	for range 2 {
		result := <-registrations
		switch {
		case result.err == nil:
			created = result.key
		case errors.Is(result.err, identity.ErrDuplicateSSHKey):
			duplicates++
		default:
			t.Fatal(result.err)
		}
	}
	digest := sha256.Sum256(key.Marshal())
	wantFingerprint := "SHA256:" + base64.RawStdEncoding.EncodeToString(digest[:])
	if duplicates != 1 || created.ID == "" || created.Title != "Work" || created.Type != ssh.KeyAlgoED25519 ||
		created.Fingerprint != wantFingerprint || created.PublicKey != canonical || created.CreatedAt.IsZero() {
		t.Fatalf("registered key = %+v, duplicate count %d", created, duplicates)
	}
	if _, err := service.Register(ctx, other, "Duplicate", canonical, request); !errors.Is(err, identity.ErrDuplicateSSHKey) {
		t.Fatalf("cross-account duplicate: %v", err)
	}
	if listed, err := service.List(ctx, other); err != nil || len(listed) != 0 {
		t.Fatalf("foreign account listed %d keys: %v", len(listed), err)
	}
	if err := service.Revoke(ctx, other, created.ID, request); !errors.Is(err, identity.ErrSSHKeyNotFound) {
		t.Fatalf("foreign account revocation: %v", err)
	}

	if err := service.CheckSSHKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	listed, err := service.List(ctx, owner)
	if err != nil || len(listed) != 1 || listed[0].LastUsedAt != nil || listed[0].RevokedAt != nil {
		t.Fatalf("listing after a key offer = %+v, %v", listed, err)
	}
	if authenticated, err := service.UseSSHKey(ctx, key); err != nil || authenticated.ID != owner.ID {
		t.Fatalf("signed key resolved to %q, %v", authenticated.ID, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE users SET status = 'disabled' WHERE id = $1`, owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.UseSSHKey(ctx, key); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatalf("disabled account key still works: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE users SET status = 'active' WHERE id = $1`, owner.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.Revoke(ctx, owner, created.ID, request); err != nil {
		t.Fatal(err)
	}
	if err := service.Revoke(ctx, owner, created.ID, request); !errors.Is(err, identity.ErrSSHKeyNotFound) {
		t.Fatalf("repeat revocation: %v", err)
	}
	if err := service.CheckSSHKey(ctx, key); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatalf("revoked key offer was accepted: %v", err)
	}
	if _, err := service.UseSSHKey(ctx, key); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatalf("revoked key signature was accepted: %v", err)
	}
	listed, err = service.List(ctx, owner)
	if err != nil || len(listed) != 1 || listed[0].LastUsedAt == nil || listed[0].RevokedAt == nil {
		t.Fatalf("listing after revoke = %+v, %v", listed, err)
	}
	var added, removed int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE action = $1), count(*) FILTER (WHERE action = $2)
		FROM audit_events WHERE scope_id = $3 AND subject_id = $4 AND subject_type = $5`,
		audit.ActionSSHKeyAdded, audit.ActionSSHKeyRemoved, owner.ID, created.ID, audit.SubjectSSHKey).Scan(&added, &removed); err != nil {
		t.Fatal(err)
	}
	if added != 1 || removed != 1 {
		t.Fatalf("audit events = %d added, %d removed", added, removed)
	}
}
