-- Additive. The journal bridges Git refs and PostgreSQL. Only this release
-- records and reconciles push intents.
CREATE TABLE webhook_push_journal (
    repository_id uuid PRIMARY KEY REFERENCES repositories(id) ON DELETE CASCADE,
    id            uuid NOT NULL UNIQUE,
    sender_id     uuid,
    sender_app_id uuid,
    commands      jsonb NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX webhook_push_journal_created_idx ON webhook_push_journal(created_at, repository_id);
