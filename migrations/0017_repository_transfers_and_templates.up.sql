-- Repository ownership transfers and repository templates.
--
-- A transfer is durable and remains pending until the receiving user or an
-- owner of the receiving organization accepts it. The repository's immutable
-- storage_id is deliberately untouched by acceptance.

ALTER TABLE repositories
    ADD COLUMN is_template BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE repository_transfers (
    id                   UUID PRIMARY KEY,
    repository_id        UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    source_owner_id      UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    source_organization_id UUID REFERENCES organizations(id) ON DELETE SET NULL,
    target_owner_id      UUID REFERENCES users(id) ON DELETE CASCADE,
    target_organization_id UUID REFERENCES organizations(id) ON DELETE CASCADE,
    initiated_by         UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    status               TEXT NOT NULL DEFAULT 'pending',
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT repository_transfers_target_check CHECK (
        (target_owner_id IS NOT NULL) <> (target_organization_id IS NOT NULL)
    ),
    CONSTRAINT repository_transfers_status_check CHECK (
        status IN ('pending', 'accepted', 'declined', 'canceled')
    )
);

CREATE UNIQUE INDEX repository_transfers_pending_repository_key
    ON repository_transfers(repository_id) WHERE status = 'pending';
CREATE INDEX repository_transfers_target_owner_idx
    ON repository_transfers(target_owner_id, status, created_at DESC)
    WHERE target_owner_id IS NOT NULL;
CREATE INDEX repository_transfers_target_organization_idx
    ON repository_transfers(target_organization_id, status, created_at DESC)
    WHERE target_organization_id IS NOT NULL;
CREATE INDEX repository_transfers_repository_idx
    ON repository_transfers(repository_id, created_at DESC);

