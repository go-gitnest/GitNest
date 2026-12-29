CREATE TABLE oauth_apps (
    id                 UUID PRIMARY KEY,
    owner_id           UUID NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    client_id          TEXT NOT NULL UNIQUE,
    client_secret_hash BYTEA,
    name               TEXT NOT NULL,
    homepage_url       TEXT NOT NULL,
    callback_urls      TEXT[] NOT NULL CHECK (cardinality(callback_urls) > 0),
    requested_scopes   TEXT[] NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (client_secret_hash IS NULL OR octet_length(client_secret_hash) = 32)
);

CREATE TABLE oauth_authorizations (
    id         UUID PRIMARY KEY,
    app_id     UUID NOT NULL REFERENCES oauth_apps (id) ON DELETE CASCADE,
    user_id    UUID NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    scopes     TEXT[] NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at TIMESTAMPTZ
);

CREATE UNIQUE INDEX oauth_authorizations_live_idx
    ON oauth_authorizations (user_id, app_id) WHERE revoked_at IS NULL;

-- A denied request also claims its state, without an authorization or code.
CREATE TABLE oauth_authorization_codes (
    app_id           UUID NOT NULL REFERENCES oauth_apps (id) ON DELETE CASCADE,
    state_hash       BYTEA NOT NULL CHECK (octet_length(state_hash) = 32),
    authorization_id UUID REFERENCES oauth_authorizations (id) ON DELETE CASCADE,
    code_hash        BYTEA UNIQUE CHECK (octet_length(code_hash) = 32),
    redirect_uri     TEXT NOT NULL,
    code_challenge   TEXT,
    expires_at       TIMESTAMPTZ NOT NULL,
    used_at          TIMESTAMPTZ,
    PRIMARY KEY (app_id, state_hash),
    CHECK ((authorization_id IS NULL) = (code_hash IS NULL))
);

CREATE TABLE oauth_tokens (
    id                 UUID PRIMARY KEY,
    authorization_id   UUID NOT NULL REFERENCES oauth_authorizations (id) ON DELETE CASCADE,
    access_token_hash  BYTEA NOT NULL UNIQUE CHECK (octet_length(access_token_hash) = 32),
    refresh_token_hash BYTEA NOT NULL UNIQUE CHECK (octet_length(refresh_token_hash) = 32),
    expires_at         TIMESTAMPTZ NOT NULL,
    refresh_expires_at TIMESTAMPTZ NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at         TIMESTAMPTZ
);

CREATE INDEX oauth_tokens_authorization_idx ON oauth_tokens (authorization_id);

ALTER TABLE audit_events
    DROP CONSTRAINT audit_events_actor_kind_check,
    ADD CONSTRAINT audit_events_actor_kind_check
        CHECK (actor_kind IN ('user', 'admin', 'system', 'anonymous', 'oauth_app', 'github_app', 'installation'));
