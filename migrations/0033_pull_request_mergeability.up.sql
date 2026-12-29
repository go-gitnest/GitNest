-- Conflict detection (W3.17): one durable mergeability row per pull
-- request, pinned to the exact base/head pair it describes. The row is the
-- job as well as the result: state 'unknown' for the current pair means a
-- computation is pending, and the worker claims it by name. Creating a pull
-- request or recording a base/head update rewrites the row to 'unknown' for
-- the new pair in the same transaction, so a reader can never see the
-- previous pair's mergeable result while recomputation is pending. A result
-- for a pair the pull request has since left is stale and reads as unknown.
--
-- Rollback limit: additive. Earlier binaries ignore this table and keep
-- deciding conflicts while building a merge candidate. Dropping it discards
-- computed states and pending jobs; the worker would recompute from the
-- pull-request rows if it were recreated.
CREATE TABLE pull_request_mergeability (
    pull_request_id UUID PRIMARY KEY REFERENCES pull_requests(id) ON DELETE CASCADE,
    state           TEXT NOT NULL DEFAULT 'unknown'
                    CHECK (state IN ('unknown', 'mergeable', 'conflicting')),
    base_oid        TEXT NOT NULL,
    head_oid        TEXT NOT NULL,
    conflicting_paths TEXT[] NOT NULL DEFAULT '{}',
    conflicting_paths_truncated BOOLEAN NOT NULL DEFAULT FALSE,
    computed_at     TIMESTAMPTZ,
    requested_at    TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp(),

    CONSTRAINT pull_request_mergeability_oid_check CHECK (base_oid <> '' AND head_oid <> ''),
    -- Unknown is exactly "not computed yet"; a computed state always
    -- carries the time it was computed.
    CONSTRAINT pull_request_mergeability_computed_check CHECK (
        (state = 'unknown') = (computed_at IS NULL)
    ),
    CONSTRAINT pull_request_mergeability_paths_check CHECK (
        state = 'conflicting'
        OR (cardinality(conflicting_paths) = 0 AND NOT conflicting_paths_truncated)
    )
);

-- The worker drains pending jobs oldest first.
CREATE INDEX pull_request_mergeability_pending_idx
    ON pull_request_mergeability (requested_at, pull_request_id)
    WHERE state = 'unknown';

-- Existing open pull requests start unknown; the worker computes them on
-- its first pass instead of any reader guessing mergeable.
INSERT INTO pull_request_mergeability (pull_request_id, base_oid, head_oid)
SELECT id, resolved_base_oid, resolved_head_oid
FROM pull_requests
WHERE state = 'open'
ON CONFLICT (pull_request_id) DO NOTHING;
