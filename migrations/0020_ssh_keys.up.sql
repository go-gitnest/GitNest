-- Account-level SSH keys. Additive: the previous release can still run against
-- this schema. Dropping the table would discard registered keys and revocations.
CREATE TABLE ssh_keys (
    id           UUID        PRIMARY KEY,
    user_id      UUID        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    title        TEXT        NOT NULL,
    key_type     TEXT        NOT NULL,
    fingerprint  TEXT        NOT NULL UNIQUE,
    public_key   TEXT        NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_used_at TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ,

    CONSTRAINT ssh_keys_title_check CHECK (length(title) BETWEEN 1 AND 100)
);

CREATE INDEX ssh_keys_user_id_created_at_idx ON ssh_keys (user_id, created_at DESC, id DESC);
