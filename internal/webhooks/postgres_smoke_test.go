package webhooks_test

import (
	"context"
	"testing"

	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/webhooks/event"
	"github.com/google/uuid"
)

func TestWebhookOutboxPrivateScopeAndIdempotency(t *testing.T) {
	schema := postgrestest.NewSchema(t)
	db := schema.Client.DB
	ctx := context.Background()
	owner, repo, foreignOrg := uuid.NewString(), uuid.NewString(), uuid.NewString()
	matching, foreign := uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,username,username_folded,email,password_hash)
		VALUES ($1,'owner','owner','owner@example.com','x')`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO repositories(id,owner_id,name,name_folded,visibility,storage_id)
		VALUES ($1,$2,'repo','repo','private',$3)`, repo, owner, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO organizations(id,login,login_folded,display_name)
		VALUES ($1,'foreign','foreign','Foreign')`, foreignOrg); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO webhook_subscriptions
		(id,organization_id,target_url,secret,events,active,content_type)
		VALUES ($1,$2,'https://example.test/hook','cipher',ARRAY['issue'],TRUE,'application/json')`, foreign, foreignOrg); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ id, repo string }{{matching, repo}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO webhook_subscriptions
			(id,repository_id,target_url,secret,events,active,content_type)
			VALUES ($1,$2,'https://example.test/hook','cipher',ARRAY['issue'],TRUE,'application/json')`, row.id, row.repo); err != nil {
			t.Fatal(err)
		}
	}
	in := event.Occurrence{Name: event.EventIssue, Action: "opened", Key: "change-1", RepositoryID: repo, SenderID: owner}
	for range 2 {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := event.Enqueue(ctx, tx, in, map[string]any{"issue": map[string]any{"id": "i"}}); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM webhook_deliveries`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("deliveries = %d, want exactly one", count)
	}
}
