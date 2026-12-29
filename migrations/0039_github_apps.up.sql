CREATE TABLE apps (
    id                 UUID PRIMARY KEY,
    app_number         BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    owner_user_id      UUID REFERENCES users (id) ON DELETE CASCADE,
    owner_org_id       UUID REFERENCES organizations (id) ON DELETE CASCADE,
    slug               TEXT NOT NULL UNIQUE,
    name               TEXT NOT NULL,
    description        TEXT,
    homepage_url       TEXT NOT NULL,
    client_id          TEXT NOT NULL UNIQUE,
    client_secret_hash BYTEA NOT NULL CHECK (octet_length(client_secret_hash) = 32),
    permissions        JSONB NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK ((owner_user_id IS NOT NULL) <> (owner_org_id IS NOT NULL))
);

-- The signing key is delivered at creation. Authentication only needs the
-- verification key, so the private key has no stored copy.
CREATE TABLE app_public_keys (
    id          UUID PRIMARY KEY,
    app_id      UUID NOT NULL REFERENCES apps (id) ON DELETE CASCADE,
    public_key  BYTEA NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at  TIMESTAMPTZ
);

CREATE UNIQUE INDEX app_public_keys_active_idx ON app_public_keys (app_id) WHERE revoked_at IS NULL;

CREATE TABLE app_installations (
    id                  UUID PRIMARY KEY,
    installation_number BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    app_id              UUID NOT NULL REFERENCES apps (id) ON DELETE CASCADE,
    target_user_id      UUID REFERENCES users (id) ON DELETE CASCADE,
    target_org_id       UUID REFERENCES organizations (id) ON DELETE CASCADE,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    suspended_at        TIMESTAMPTZ,
    uninstalled_at      TIMESTAMPTZ,
    CHECK ((target_user_id IS NOT NULL) <> (target_org_id IS NOT NULL))
);

CREATE UNIQUE INDEX app_installations_user_idx ON app_installations (app_id, target_user_id)
    WHERE uninstalled_at IS NULL AND target_user_id IS NOT NULL;
CREATE UNIQUE INDEX app_installations_org_idx ON app_installations (app_id, target_org_id)
    WHERE uninstalled_at IS NULL AND target_org_id IS NOT NULL;

CREATE TABLE app_installation_repositories (
    installation_id UUID NOT NULL REFERENCES app_installations (id) ON DELETE CASCADE,
    repository_id   UUID NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
    PRIMARY KEY (installation_id, repository_id)
);

CREATE TABLE installation_tokens (
    id              UUID PRIMARY KEY,
    installation_id UUID NOT NULL REFERENCES app_installations (id) ON DELETE CASCADE,
    token_hash      BYTEA NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    repository_ids  UUID[] NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL,
    expires_at      TIMESTAMPTZ NOT NULL CHECK (expires_at > created_at AND expires_at <= created_at + INTERVAL '1 hour'),
    revoked_at      TIMESTAMPTZ
);

CREATE INDEX installation_tokens_installation_idx ON installation_tokens (installation_id) WHERE revoked_at IS NULL;

ALTER TABLE issues ADD COLUMN author_app_id UUID REFERENCES apps (id) ON DELETE SET NULL;
ALTER TABLE issues ADD CONSTRAINT issue_one_author_check CHECK (author_id IS NULL OR author_app_id IS NULL);
