-- Additive. Older binaries can read these user rows, and the empty password
-- hash prevents password authentication. Retain the ownership column and
-- keys when downgrading to preserve credential ownership and revocation.

ALTER TABLE users ADD COLUMN machine_organization_id uuid REFERENCES organizations(id) ON DELETE RESTRICT;
ALTER TABLE users ADD CONSTRAINT users_machine_credentials_check
    CHECK (machine_organization_id IS NULL OR (password_hash = '' AND NOT is_admin));

CREATE INDEX users_machine_organization_idx ON users(machine_organization_id, username_folded)
    WHERE machine_organization_id IS NOT NULL;

CREATE TABLE deploy_keys (
    id             uuid PRIMARY KEY,
    repository_id  uuid NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    created_by     uuid REFERENCES users(id) ON DELETE SET NULL,
    title          text NOT NULL CHECK (length(title) BETWEEN 1 AND 100),
    key_type       text NOT NULL,
    fingerprint    text NOT NULL UNIQUE,
    public_key     text NOT NULL,
    read_only      boolean NOT NULL DEFAULT true,
    created_at     timestamptz NOT NULL DEFAULT now(),
    last_used_at   timestamptz,
    revoked_at     timestamptz
);

CREATE INDEX deploy_keys_repository_idx ON deploy_keys(repository_id, created_at, id);
CREATE INDEX deploy_keys_created_by_idx ON deploy_keys(created_by) WHERE created_by IS NOT NULL;

ALTER TABLE audit_events
    DROP CONSTRAINT audit_events_actor_kind_check,
    ADD CONSTRAINT audit_events_actor_kind_check
        CHECK (actor_kind IN ('user', 'admin', 'system', 'anonymous', 'oauth_app', 'github_app', 'installation', 'machine_user', 'deploy_key')),
    DROP CONSTRAINT audit_events_actor_pairs_check,
    ADD CONSTRAINT audit_events_actor_pairs_check
        CHECK ((actor_kind IN ('user', 'admin', 'machine_user')) = (actor_id IS NOT NULL));
