-- A thread owns its anchor and resolution. Its comments can be soft-deleted
-- without changing either. Deleting a pull request removes its threads and comments.
-- Rollback limit: additive. Earlier binaries ignore these tables. Dropping them
-- would discard review discussion and resolution history.
CREATE TABLE review_threads (
    id              UUID PRIMARY KEY,
    pull_request_id UUID NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    file_path       TEXT NOT NULL,
    side            TEXT NOT NULL,
    line            INTEGER NOT NULL,
    head_oid        TEXT NOT NULL,
    resolved_at     TIMESTAMPTZ,
    resolved_by     UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp(),

    CONSTRAINT review_threads_anchor_check CHECK (
        octet_length(file_path) BETWEEN 1 AND 4096
        AND side IN ('left', 'right') AND line > 0 AND head_oid <> ''
    ),
    CONSTRAINT review_threads_resolution_check CHECK (resolved_at IS NOT NULL OR resolved_by IS NULL)
);

CREATE INDEX review_threads_pull_request_id_created_at_idx
    ON review_threads (pull_request_id, created_at, id);
CREATE INDEX review_threads_pull_request_id_unresolved_idx
    ON review_threads (pull_request_id, created_at, id) WHERE resolved_at IS NULL;
CREATE INDEX review_threads_resolved_by_idx ON review_threads (resolved_by);

CREATE TABLE review_comments (
    id         UUID PRIMARY KEY,
    thread_id  UUID NOT NULL REFERENCES review_threads(id) ON DELETE CASCADE,
    author_id  UUID REFERENCES users(id) ON DELETE SET NULL,
    body       TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp(),
    edited_at  TIMESTAMPTZ,
    deleted_at TIMESTAMPTZ,
    deleted_by UUID REFERENCES users(id) ON DELETE SET NULL,
    version    INTEGER NOT NULL DEFAULT 1,

    CONSTRAINT review_comments_body_check CHECK (
        (deleted_at IS NULL AND length(body) BETWEEN 1 AND 65536)
        OR (deleted_at IS NOT NULL AND body = '')
    ),
    CONSTRAINT review_comments_deletion_check CHECK (deleted_at IS NOT NULL OR deleted_by IS NULL),
    CONSTRAINT review_comments_version_check CHECK (version >= 1)
);

CREATE INDEX review_comments_thread_id_created_at_idx
    ON review_comments (thread_id, created_at, id);
CREATE INDEX review_comments_author_id_thread_id_idx ON review_comments (author_id, thread_id);
CREATE INDEX review_comments_deleted_by_idx ON review_comments (deleted_by);
