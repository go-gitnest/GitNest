-- Immutable pull-request comparison snapshots let review threads retain the
-- code they were made against while the pull request advances. The outdated
-- flag is maintained in the same lifecycle transaction as a new snapshot.
-- Rollback limit: additive. Earlier binaries can continue reading pull
-- requests and threads because the new columns are nullable/defaulted. The
-- version and historical anchor rows are intentionally retained.

CREATE TABLE pull_request_versions (
    id                UUID PRIMARY KEY,
    pull_request_id   UUID NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    base_oid          TEXT NOT NULL,
    head_oid          TEXT NOT NULL,
    patch_fingerprint TEXT NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp(),

    CONSTRAINT pull_request_versions_oid_check CHECK (base_oid <> '' AND head_oid <> '')
);

CREATE INDEX pull_request_versions_pull_request_id_created_at_idx
    ON pull_request_versions (pull_request_id, created_at, id);

ALTER TABLE pull_requests ADD COLUMN current_diff_version_id UUID;

-- Existing pull requests get a baseline with their recorded revisions. Their
-- patch fingerprint becomes available when the service computes the diff.
INSERT INTO pull_request_versions (id, pull_request_id, base_oid, head_oid, patch_fingerprint, created_at)
SELECT md5('gitnest:pull-request-version:' || id::text)::uuid,
       id, resolved_base_oid, resolved_head_oid,
       '',
       created_at
FROM pull_requests;

UPDATE pull_requests p
SET current_diff_version_id = v.id
FROM pull_request_versions v
WHERE v.pull_request_id = p.id;

ALTER TABLE pull_requests
    ADD CONSTRAINT pull_requests_current_diff_version_fk
    FOREIGN KEY (current_diff_version_id) REFERENCES pull_request_versions(id);

ALTER TABLE review_threads
    ADD COLUMN diff_version_id UUID,
    ADD COLUMN outdated BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN anchor_fingerprint TEXT NOT NULL DEFAULT '';

UPDATE review_threads t
SET diff_version_id = CASE WHEN t.head_oid = p.resolved_head_oid THEN p.current_diff_version_id END,
    outdated = t.head_oid <> p.resolved_head_oid
FROM pull_requests p
WHERE p.id = t.pull_request_id;

ALTER TABLE review_threads
    ADD CONSTRAINT review_threads_diff_version_fk
    FOREIGN KEY (diff_version_id) REFERENCES pull_request_versions(id);

CREATE INDEX review_threads_pull_request_id_outdated_idx
    ON review_threads (pull_request_id, outdated, created_at, id);
