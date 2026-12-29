-- Additive. Older binaries can use the schema, but only this release writes
-- webhook events and processes deliveries.

CREATE TABLE webhook_subscriptions (
    id              uuid PRIMARY KEY,
    repository_id   uuid REFERENCES repositories(id) ON DELETE CASCADE,
    organization_id uuid REFERENCES organizations(id) ON DELETE CASCADE,
    app_id          uuid REFERENCES apps(id) ON DELETE CASCADE,
    target_url      text NOT NULL CHECK (length(target_url) BETWEEN 1 AND 2048),
    secret          bytea NOT NULL,
    events          text[] NOT NULL CHECK (cardinality(events) > 0),
    active          boolean NOT NULL DEFAULT true,
    content_type    text NOT NULL CHECK (content_type IN ('application/json', 'application/x-www-form-urlencoded')),
    legacy_sha1     boolean NOT NULL DEFAULT false,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    deleted_at      timestamptz,
    CONSTRAINT webhook_subscriptions_scope_check CHECK (num_nonnulls(repository_id, organization_id, app_id) = 1)
);

CREATE INDEX webhook_subscriptions_repository_idx ON webhook_subscriptions(repository_id, created_at, id);
CREATE INDEX webhook_subscriptions_organization_idx ON webhook_subscriptions(organization_id, created_at, id);
CREATE INDEX webhook_subscriptions_app_idx ON webhook_subscriptions(app_id, created_at, id);

-- Immutable event bytes used for delivery and replay. They are separate from
-- the delivery log so that API inspection never reads or returns a raw body.
CREATE TABLE webhook_events (
    id              uuid PRIMARY KEY,
    change_key      text NOT NULL,
    name            text NOT NULL,
    version         integer NOT NULL CHECK (version > 0),
    repository_id   uuid,
    owner_user_id   uuid,
    organization_id uuid,
    installation_id uuid,
    resource        text NOT NULL,
    payload         bytea NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (name, change_key)
);

CREATE INDEX webhook_events_retention_idx ON webhook_events(created_at, id);

CREATE TABLE webhook_deliveries (
    id                  uuid PRIMARY KEY,
    subscription_id     uuid NOT NULL REFERENCES webhook_subscriptions(id) ON DELETE CASCADE,
    event_id            uuid NOT NULL REFERENCES webhook_events(id) ON DELETE CASCADE,
    installation_id     uuid,
    installation_number bigint,
    installation_target text,
    installation_target_id uuid,
    content_type        text NOT NULL,
    legacy_sha1         boolean NOT NULL,
    state               text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'delivering', 'succeeded', 'failed')),
    next_attempt_at     timestamptz NOT NULL DEFAULT now(),
    cycle_started_at    timestamptz NOT NULL DEFAULT now(),
    cycle_attempts      integer NOT NULL DEFAULT 0,
    attempt_count       integer NOT NULL DEFAULT 0,
    lease_until         timestamptz,
    created_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (subscription_id, event_id)
);

CREATE INDEX webhook_deliveries_event_idx ON webhook_deliveries(event_id);
CREATE INDEX webhook_deliveries_pending_idx ON webhook_deliveries(next_attempt_at, id) WHERE state IN ('pending', 'delivering');
CREATE INDEX webhook_deliveries_subscription_state_idx ON webhook_deliveries(subscription_id, state, created_at DESC, id DESC);
CREATE UNIQUE INDEX webhook_deliveries_in_flight_idx ON webhook_deliveries(subscription_id) WHERE state = 'delivering';

CREATE TABLE webhook_delivery_attempts (
    delivery_id     uuid NOT NULL REFERENCES webhook_deliveries(id) ON DELETE CASCADE,
    attempt         integer NOT NULL CHECK (attempt > 0),
    request_headers jsonb NOT NULL DEFAULT '{}',
    body_digest     bytea CHECK (octet_length(body_digest) = 32),
    body_size       integer,
    response_status integer,
    response_prefix text NOT NULL DEFAULT '',
    error_code      text NOT NULL DEFAULT '',
    duration_ms     bigint,
    created_at      timestamptz NOT NULL DEFAULT now(),
    finished_at     timestamptz,
    PRIMARY KEY (delivery_id, attempt),
    CHECK (octet_length(response_prefix) <= 1024)
);
