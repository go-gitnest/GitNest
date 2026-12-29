-- W5.14 replayable Actions credentials and run-scoped workflow tokens.
-- Values in secrets are authenticated-encryption envelopes. The plaintext is
-- never part of a run, queue, or API projection.

ALTER TABLE workflow_runs ADD COLUMN planning_error TEXT NOT NULL DEFAULT '';

CREATE TABLE environments (
    id            UUID PRIMARY KEY,
    repository_id UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT environments_name_check CHECK (char_length(name) BETWEEN 1 AND 255),
    CONSTRAINT environments_repository_name_key UNIQUE (repository_id, name)
);

CREATE TABLE secrets (
    id              UUID PRIMARY KEY,
    name            TEXT NOT NULL,
    repository_id   UUID REFERENCES repositories(id) ON DELETE CASCADE,
    organization_id UUID REFERENCES organizations(id) ON DELETE CASCADE,
    environment_id  UUID REFERENCES environments(id) ON DELETE CASCADE,
    encrypted_value BYTEA NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT secrets_name_check CHECK (char_length(name) BETWEEN 1 AND 255),
    CONSTRAINT secrets_scope_check CHECK (num_nonnulls(repository_id, organization_id, environment_id) = 1)
);

CREATE UNIQUE INDEX secrets_repository_name_key
    ON secrets(repository_id, name) WHERE repository_id IS NOT NULL;
CREATE UNIQUE INDEX secrets_organization_name_key
    ON secrets(organization_id, name) WHERE organization_id IS NOT NULL;
CREATE UNIQUE INDEX secrets_environment_name_key
    ON secrets(environment_id, name) WHERE environment_id IS NOT NULL;

CREATE TABLE variables (
    id              UUID PRIMARY KEY,
    name            TEXT NOT NULL,
    value           TEXT NOT NULL,
    repository_id   UUID REFERENCES repositories(id) ON DELETE CASCADE,
    organization_id UUID REFERENCES organizations(id) ON DELETE CASCADE,
    environment_id  UUID REFERENCES environments(id) ON DELETE CASCADE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT variables_name_check CHECK (char_length(name) BETWEEN 1 AND 255),
    CONSTRAINT variables_scope_check CHECK (num_nonnulls(repository_id, organization_id, environment_id) = 1)
);

CREATE UNIQUE INDEX variables_repository_name_key
    ON variables(repository_id, name) WHERE repository_id IS NOT NULL;
CREATE UNIQUE INDEX variables_organization_name_key
    ON variables(organization_id, name) WHERE organization_id IS NOT NULL;
CREATE UNIQUE INDEX variables_environment_name_key
    ON variables(environment_id, name) WHERE environment_id IS NOT NULL;

-- Organization Actions secrets are opt-in per repository. A repository with
-- no row here cannot resolve any organization-scoped secret.
CREATE TABLE repository_action_secret_access (
    repository_id   UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    enabled         BOOLEAN NOT NULL DEFAULT TRUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (repository_id, organization_id)
);

CREATE TABLE workflow_tokens (
    id              UUID PRIMARY KEY,
    run_id          UUID NOT NULL UNIQUE REFERENCES workflow_runs(id) ON DELETE CASCADE,
    repository_id   UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    token_hash      BYTEA NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    permissions     JSONB NOT NULL CHECK (jsonb_typeof(permissions) = 'object'),
    fork_no_secrets BOOLEAN NOT NULL DEFAULT FALSE,
    expires_at      TIMESTAMPTZ NOT NULL,
    revoked_at      TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX workflow_tokens_run_idx ON workflow_tokens(run_id);
CREATE INDEX workflow_tokens_repository_idx ON workflow_tokens(repository_id, created_at DESC);
CREATE INDEX workflow_tokens_valid_idx ON workflow_tokens(token_hash, expires_at)
    WHERE revoked_at IS NULL;

CREATE INDEX repository_action_secret_access_org_idx
    ON repository_action_secret_access(organization_id, repository_id);
