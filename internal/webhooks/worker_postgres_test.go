package webhooks

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/webhooks/event"
	"github.com/google/uuid"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWorkerDeliversSignedBodyAndStoresNoSecret(t *testing.T) {
	schema := postgrestest.NewSchema(t)
	db := schema.Client.DB
	ctx := context.Background()
	owner, repo, subID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,username,username_folded,email,password_hash)
		VALUES ($1,'owner','owner','owner@example.com','x')`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO repositories(id,owner_id,name,name_folded,visibility,storage_id)
		VALUES ($1,$2,'repo','repo','private',$3)`, repo, owner, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	cipher, err := NewSecretCipher([]byte("instance secret key"))
	if err != nil {
		t.Fatal(err)
	}
	secret := "delivery signing secret"
	if _, err := db.ExecContext(ctx, `INSERT INTO webhook_subscriptions
		(id,repository_id,target_url,secret,events,active,content_type)
		VALUES ($1,$2,'https://example.test/hook',$3,ARRAY['issue'],TRUE,'application/json')`,
		subID, repo, cipher.encrypt(subID, secret)); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := event.Enqueue(ctx, tx, event.Occurrence{Name: event.EventIssue, Action: "opened", Key: "worker-1", RepositoryID: repo, SenderID: owner},
		map[string]any{"issue": map[string]any{"id": "issue-1"}}); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	worker := NewWorker(db, cipher, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if Verify(body, []byte(secret), r.Header.Get("X-Hub-Signature-256"), r.Header.Get("X-Hub-Signature"), false) != nil {
			t.Fatal("receiver rejected the worker signature")
		}
		if !strings.Contains(string(body), `"issue"`) {
			t.Fatal("receiver did not get the event body")
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader("ok")), Header: make(http.Header)}, nil
	})})
	processed, err := worker.ProcessOnce(ctx)
	if err != nil || !processed {
		t.Fatalf("ProcessOnce = %v, %v", processed, err)
	}
	var state, response, prefix string
	if err := db.QueryRowContext(ctx, `SELECT d.state AS state, COALESCE(a.response_status,0)::text,
		COALESCE(a.response_prefix,'') FROM webhook_deliveries d JOIN webhook_delivery_attempts a ON a.delivery_id=d.id`).
		Scan(&state, &response, &prefix); err != nil {
		t.Fatal(err)
	}
	if state != "succeeded" || response != "204" || strings.Contains(prefix, secret) {
		t.Fatalf("delivery record leaked or failed: state=%s response=%s prefix=%q", state, response, prefix)
	}
}
