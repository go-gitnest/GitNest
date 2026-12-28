package audit_test

import (
	"context"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/google/uuid"
)

func TestFeedReaderProjectsRepositoryAndOrganizationRecords(t *testing.T) {
	schema := postgrestest.NewSchema(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	accounts := identity.NewService(identity.NewPostgresStore(schema.Client.DB), identity.Argon2idHasher{})
	owner, err := accounts.CreateInitialAdmin(ctx, identity.CreateInitialAdminInput{
		Username: "owner", Email: "owner@example.com", Password: "correct horse battery staple",
	})
	if err != nil {
		t.Fatal(err)
	}
	repositoryID := uuid.NewString()
	organizationID := uuid.NewString()
	if _, err := schema.Client.DB.ExecContext(ctx, `
		INSERT INTO repositories (id, owner_id, name, name_folded, visibility, storage_id)
		VALUES ($1, $2, 'feed-repo', 'feed-repo', 'public', $3)`, repositoryID, owner.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	reader := audit.NewReader(schema.Client.DB)
	if err := audit.Record(ctx, schema.Client.DB, audit.Event{
		Action: audit.ActionIssueClosed, ActorID: owner.ID, ActorKind: audit.ActorUser,
		ScopeType: audit.ScopeIssue, ScopeID: uuid.NewString(), SubjectType: audit.SubjectIssue,
		SubjectID: uuid.NewString(), Detail: map[string]any{"repository_id": repositoryID},
	}); err != nil {
		t.Fatal(err)
	}
	if err := audit.Record(ctx, schema.Client.DB, audit.Event{
		Action: audit.ActionOrganizationCreated, ActorID: owner.ID, ActorKind: audit.ActorUser,
		ScopeType: audit.ScopeOrganization, ScopeID: organizationID, SubjectType: "organization",
		SubjectID: organizationID,
	}); err != nil {
		t.Fatal(err)
	}
	repositoryEntries, more, err := reader.ForRepository(ctx, repositoryID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if more || len(repositoryEntries) != 1 || repositoryEntries[0].Action != audit.ActionIssueClosed || repositoryEntries[0].ActorName != "owner" {
		t.Fatalf("repository feed = %+v, more=%v", repositoryEntries, more)
	}
	organizationEntries, more, err := reader.ForOrganization(ctx, organizationID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if more || len(organizationEntries) != 1 || organizationEntries[0].Action != audit.ActionOrganizationCreated {
		t.Fatalf("organization feed = %+v, more=%v", organizationEntries, more)
	}
}
