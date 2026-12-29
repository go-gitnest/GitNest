package actions

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/workflow"
	"github.com/go-gitnest/GitNest/internal/repository"
)

func testActionCipher(t *testing.T) *SecretCipher {
	t.Helper()
	cipher, err := NewSecretCipher([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	return cipher
}

func TestSecretsAreEncryptedWriteOnlyAndResolvableByScope(t *testing.T) {
	store := NewMemoryActionSecretStore()
	service := NewSecretService(store, testActionCipher(t)).WithAuthorization(testSecretAccess{}, testSecretAccess{})
	ctx := context.Background()
	metadata, err := service.PutSecret(ctx, SecretInput{Actor: structPrincipal(), SecretTarget: SecretTarget{RepositoryID: "repo"}, Name: "TOKEN", Value: "plaintext"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(metadata.Name, "plaintext") {
		t.Fatal("secret value appeared in metadata")
	}
	encoded, err := json.Marshal(metadata)
	if err != nil || strings.Contains(string(encoded), "plaintext") {
		t.Fatalf("secret metadata returned a value: %s", encoded)
	}
	rows, err := store.ListSecretRows(ctx, SecretTarget{RepositoryID: "repo"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("stored rows = %#v, err=%v", rows, err)
	}
	if string(rows[0].EncryptedValue) == "plaintext" || strings.Contains(string(rows[0].EncryptedValue), "plaintext") {
		t.Fatalf("secret was stored as plaintext: %q", rows[0].EncryptedValue)
	}
	resolved, err := service.ResolveForJob(ctx, "repo", "", "", false)
	if err != nil || resolved.Values["TOKEN"] != "plaintext" || !resolved.Allowlist["TOKEN"] {
		t.Fatalf("resolved secret = %#v, err=%v", resolved, err)
	}
	fork, err := service.ResolveForJob(ctx, "repo", "", "", true)
	if err != nil || len(fork.Values) != 0 {
		t.Fatalf("fork secrets = %#v, err=%v", fork, err)
	}
}

func TestOrganizationSecretRequiresRepositoryOptInAndRotationIsWriteOnly(t *testing.T) {
	store := NewMemoryActionSecretStore()
	service := NewSecretService(store, testActionCipher(t)).WithAuthorization(testSecretAccess{}, testSecretAccess{})
	ctx := context.Background()
	if _, err := service.PutSecret(ctx, SecretInput{Actor: structPrincipal(), SecretTarget: SecretTarget{OrganizationID: "org"}, Name: "ORG", Value: "one"}); err != nil {
		t.Fatal(err)
	}
	if resolved, err := service.ResolveForJob(ctx, "repo", "org", "", false); err != nil || len(resolved.Values) != 0 {
		t.Fatalf("unopted organization secret = %#v, err=%v", resolved, err)
	}
	if err := service.SetOrganizationOptIn(ctx, structPrincipal(), "repo", "org", true); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolveForJob(ctx, "repo", "org", "", false); err != nil {
		t.Fatal(err)
	}
	metadata, err := service.RotateSecret(ctx, SecretInput{Actor: structPrincipal(), SecretTarget: SecretTarget{OrganizationID: "org"}, Name: "ORG", Value: "two"})
	if err != nil || metadata.Name != "ORG" {
		t.Fatalf("rotation metadata = %#v, err=%v", metadata, err)
	}
	if resolved, err := service.ResolveForJob(ctx, "repo", "org", "", false); err != nil || resolved.Values["ORG"] != "two" {
		t.Fatalf("rotated value = %#v, err=%v", resolved, err)
	}
}

func TestMissingSecretKeyFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string
		want error
	}{
		{"missing", "", ErrSecretKeyMissing},
		{"invalid", "malformed-instance-key", ErrSecretKeyInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GITNEST_SECRET_KEY", tc.key)
			if _, err := NewSecretCipherFromEnv(); !errors.Is(err, tc.want) {
				t.Fatalf("load key: %v", err)
			}
			store := NewMemoryActionSecretStore()
			service := NewSecretServiceWithInstanceKey(store, tc.key).WithRepositoryAuthorization(testSecretAccess{})
			target := SecretTarget{RepositoryID: "repo"}
			if _, err := service.PutSecret(t.Context(), SecretInput{Actor: structPrincipal(), SecretTarget: target, Name: "TOKEN", Value: "fixture"}); !errors.Is(err, tc.want) {
				t.Fatalf("create secret: %v", err)
			}
			if rows, err := store.ListSecretRows(t.Context(), target); err != nil || len(rows) != 0 {
				t.Fatalf("rows after denied write = %d, err=%v", len(rows), err)
			}
		})
	}
}

func TestSecretCipherBindsRecordIdentity(t *testing.T) {
	cipher := testActionCipher(t)
	envelope, err := cipher.Encrypt("row-1", "value")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := cipher.Decrypt("row-1", envelope); err != nil || got != "value" {
		t.Fatalf("decrypt = %q, %v", got, err)
	}
	if _, err := cipher.Decrypt("row-2", envelope); !errors.Is(err, ErrSecretEnvelope) {
		t.Fatalf("moved ciphertext error = %v", err)
	}
}

func TestWorkflowTokenPermissionsExpiryAndRevocation(t *testing.T) {
	store := NewMemoryWorkflowTokenStore()
	now := time.Unix(100, 0).UTC()
	service := NewWorkflowTokenService(store).WithClock(func() time.Time { return now })
	definition := workflow.Definition{Permissions: workflow.Permissions{"contents": "write"}}
	token, err := service.MintForRun(context.Background(), "run", "repo", definition, false, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defaultToken, err := service.MintForRun(context.Background(), "run-default", "repo", workflow.Definition{}, false, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Check(context.Background(), defaultToken.Token, "repo", "contents", WorkflowPermissionRead); err != nil {
		t.Fatalf("default read permission denied: %v", err)
	}
	if err := service.Check(context.Background(), defaultToken.Token, "repo", "contents", WorkflowPermissionWrite); !errors.Is(err, ErrWorkflowPermission) {
		t.Fatalf("default write permission = %v", err)
	}
	if err := service.Check(context.Background(), token.Token, "repo", "contents", WorkflowPermissionWrite); err != nil {
		t.Fatalf("requested write denied: %v", err)
	}
	if err := service.Check(context.Background(), token.Token, "repo", "issues", WorkflowPermissionWrite); !errors.Is(err, ErrWorkflowPermission) {
		t.Fatalf("unrequested write = %v", err)
	}
	if err := service.EndRun(context.Background(), "run"); err != nil {
		t.Fatal(err)
	}
	if err := service.Check(context.Background(), token.Token, "repo", "contents", WorkflowPermissionRead); !errors.Is(err, ErrWorkflowTokenExpired) {
		t.Fatalf("expired token = %v", err)
	}
	// A fresh token proves revocation is evaluated independently of expiry.
	service.WithClock(func() time.Time { return now })
	fresh, err := service.MintForRun(context.Background(), "run-2", "repo", workflow.Definition{}, false, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Revoke(context.Background(), fresh.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.Check(context.Background(), fresh.Token, "repo", "contents", WorkflowPermissionRead); !errors.Is(err, ErrWorkflowTokenRevoked) {
		t.Fatalf("revoked token = %v", err)
	}
	fork, err := service.MintForRun(context.Background(), "run-3", "repo", workflow.Definition{Permissions: workflow.Permissions{"contents": "write"}}, true, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Check(context.Background(), fork.Token, "repo", "contents", WorkflowPermissionWrite); !errors.Is(err, ErrWorkflowPermission) {
		t.Fatalf("fork write permission = %v", err)
	}
}

func structPrincipal() repository.Principal { return repository.User("actor", false) }

type testSecretAccess struct{}

func (testSecretAccess) RequireResource(_ context.Context, actor repository.Principal, repoID, _ string, _, _ repository.Level) (repository.Repository, repository.Level, error) {
	if actor.UserID != "actor" {
		return repository.Repository{}, repository.LevelNone, repository.ErrForbidden
	}
	return repository.Repository{ID: repoID, OrganizationID: "org"}, repository.LevelAdmin, nil
}

func (testSecretAccess) RequireOwner(_ context.Context, actor repository.Principal, orgID string) error {
	if actor.UserID != "actor" || orgID != "org" {
		return ErrSecretForbidden
	}
	return nil
}
