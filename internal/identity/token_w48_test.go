package identity

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestW48ClassicScopesHaveAStableRegistry(t *testing.T) {
	for _, scope := range []string{ScopeRepo, ScopeReadOrg, ScopeWorkflow, ScopePackages, ScopeAdminPublicKey, ScopeAdminOrg} {
		input, err := (NewTokenInput{
			UserID: "user", Name: "automation", Kind: TokenKindClassic, Scopes: []string{scope},
		}).ValidateNormalized()
		if err != nil || len(input.Scopes) != 1 || input.Scopes[0] != scope {
			t.Fatalf("scope %q normalized as %+v, err %v", scope, input, err)
		}
	}
	if _, err := (NewTokenInput{UserID: "user", Name: "automation", Kind: TokenKindClassic, Scopes: []string{"unknown:scope"}}).ValidateNormalized(); err == nil {
		t.Fatal("an unknown classic scope was accepted")
	}
}

func TestW48FineGrainedSelectorAndPermissionsNormalize(t *testing.T) {
	input, err := (NewTokenInput{
		UserID: "user", Name: "one-repo", Kind: TokenKindFineGrained,
		Selector:    SelectorSelectedRepositories,
		Permissions: []FineGrainedPermission{{Resource: "contents", Level: "write", RepositoryID: "repo-1"}},
	}).ValidateNormalized()
	if err != nil {
		t.Fatal(err)
	}
	if input.Selector != SelectorSelectedRepositories || len(input.Permissions) != 1 || input.Permissions[0].RepositoryID != "repo-1" {
		t.Fatalf("normalized fine-grained token = %+v", input)
	}
	if _, err := (NewTokenInput{UserID: "user", Name: "missing", Kind: TokenKindFineGrained, Selector: SelectorSelectedRepositories}).ValidateNormalized(); err == nil {
		t.Fatal("a selected-repository token without permissions was accepted")
	}
}

func TestW48ExpiredTokenIsRejectedAndItsValueIsNotRecoverable(t *testing.T) {
	service, store, member := tokenFixture(t)
	expires := time.Now().Add(time.Hour)
	created, err := service.CreateToken(context.Background(), CreateTokenInput{
		ActorID: member.ID, Name: "expires", Kind: TokenKindClassic, ExpiresAt: &expires,
	})
	if err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	expired := time.Now().Add(-time.Minute)
	store.tokens[created.Token.ID].token.ExpiresAt = &expired
	store.mu.Unlock()
	if _, _, err := service.ResolveToken(context.Background(), created.Value); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("expired token error = %v, want ErrExpiredToken", err)
	}
	if strings.Contains(created.Token.Name, created.Value) || strings.Contains(created.Token.Prefix, created.Value) {
		t.Fatal("token metadata contains the complete token value")
	}
}

func TestW48LogoutRevokesAPersonalAccessToken(t *testing.T) {
	service, _, member := tokenFixture(t)
	created, err := service.CreateToken(context.Background(), CreateTokenInput{ActorID: member.ID, Name: "logout", Kind: TokenKindClassic})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Logout(context.Background(), created.Value); err != nil {
		t.Fatalf("Logout PAT: %v", err)
	}
	if _, _, err := service.ResolveToken(context.Background(), created.Value); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("resolved logged-out PAT as %v", err)
	}
}
