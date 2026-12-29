-- Reviews keep the head object ID from submission. They remain part of the
-- pull request's history and are removed when the pull request is deleted.
-- Rollback limit: additive. Earlier binaries ignore this table. Dropping it
-- would discard review history.
CREATE TABLE reviews (
    id              UUID PRIMARY KEY,
    pull_request_id UUID NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    reviewer_id     UUID REFERENCES users(id) ON DELETE SET NULL,
    state           TEXT NOT NULL,
    body            TEXT NOT NULL DEFAULT '',
    head_oid        TEXT NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp(),

    CONSTRAINT reviews_state_check CHECK (state IN ('comment', 'approved', 'changes_requested')),
    CONSTRAINT reviews_body_check CHECK (length(body) <= 65536),
    CONSTRAINT reviews_head_oid_check CHECK (head_oid <> '')
);

CREATE INDEX reviews_pull_request_id_created_at_idx
    ON reviews (pull_request_id, created_at DESC, id DESC);
CREATE INDEX reviews_reviewer_id_idx ON reviews (reviewer_id);
