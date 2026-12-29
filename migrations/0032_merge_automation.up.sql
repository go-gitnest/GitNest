-- Merge automation (W3.15): a per-pull-request auto-merge intent and a
-- per-repository merge queue. Both name the account that requested the merge;
-- the worker re-checks that account's access before publishing, so a revoked
-- grant cancels the pending action instead of merging under stale authority.
-- A disabled auto-merge row is kept until the worker observes it, which lets
-- the in-flight publication guard distinguish "disabled" from "replaced".
--
-- Rollback limit: additive. Earlier binaries ignore these tables. Dropping
-- them discards pending merge requests and queue order.
CREATE TABLE auto_merge_requests (
    id              UUID PRIMARY KEY,
    pull_request_id UUID NOT NULL UNIQUE REFERENCES pull_requests(id) ON DELETE CASCADE,
    requested_by    UUID REFERENCES users(id) ON DELETE SET NULL,
    method          TEXT NOT NULL CHECK (method IN ('merge', 'squash', 'rebase')),
    is_enabled      BOOLEAN NOT NULL DEFAULT TRUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp()
);

CREATE INDEX auto_merge_requests_requested_by_idx ON auto_merge_requests (requested_by);

-- Only pending entries live here. The audit ledger retains their outcomes.
CREATE TABLE merge_queue_entries (
    id              UUID PRIMARY KEY,
    position        BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    repository_id   UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    pull_request_id UUID NOT NULL UNIQUE REFERENCES pull_requests(id) ON DELETE CASCADE,
    requested_by    UUID REFERENCES users(id) ON DELETE SET NULL,
    method          TEXT NOT NULL CHECK (method IN ('merge', 'squash', 'rebase')),
    base_ref        TEXT NOT NULL,
    base_oid        TEXT NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp(),

    -- The entry is pinned to the target tip it was validated against. The
    -- worker refuses the entry once the target ref moves, rather than
    -- merging against a base nobody re-validated.
    CONSTRAINT merge_queue_entries_base_check CHECK (base_ref <> '' AND base_oid <> '')
);

CREATE INDEX merge_queue_entries_repository_id_position_idx ON merge_queue_entries (repository_id, position);
CREATE INDEX merge_queue_entries_requested_by_idx ON merge_queue_entries (requested_by);
