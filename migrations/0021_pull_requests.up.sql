-- Pull-request creation and lifecycle.
--
-- Pull requests draw from repositories.next_issue_number, the same transactional
-- counter used by issues. A failed insert therefore does not consume a number and
-- issue and pull-request URLs remain unambiguous.
--
-- Rollback limit: additive. Earlier binaries ignore this table and the widened
-- audit scope constraint. Dropping the table would lose pull requests and is not
-- a reversible operator operation.

ALTER TABLE audit_events DROP CONSTRAINT audit_events_scope_type_check;
ALTER TABLE audit_events ADD CONSTRAINT audit_events_scope_type_check
    CHECK (scope_type IN ('instance', 'account', 'repository', 'issue', 'comment', 'label', 'milestone', 'organization', 'pull_request'));

CREATE TABLE pull_requests (
    id                 UUID PRIMARY KEY,
    repository_id      UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    number             BIGINT NOT NULL,
    author_id          UUID REFERENCES users(id) ON DELETE SET NULL,
    title              TEXT NOT NULL,
    body               TEXT NOT NULL DEFAULT '',
    base_ref           TEXT NOT NULL,
    head_repository_id UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    head_ref           TEXT NOT NULL,
    resolved_base_oid  TEXT NOT NULL,
    resolved_head_oid  TEXT NOT NULL,
    merge_base_oid     TEXT NOT NULL,
    state              TEXT NOT NULL DEFAULT 'open',
    draft              BOOLEAN NOT NULL DEFAULT FALSE,
    closed_at          TIMESTAMPTZ,
    closed_by          UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version            INTEGER NOT NULL DEFAULT 1,

    CONSTRAINT pull_requests_repository_id_number_key UNIQUE (repository_id, number),
    CONSTRAINT pull_requests_title_check CHECK (length(title) BETWEEN 1 AND 256),
    CONSTRAINT pull_requests_body_check CHECK (length(body) <= 65536),
    CONSTRAINT pull_requests_refs_check CHECK (base_ref <> '' AND head_ref <> ''),
    CONSTRAINT pull_requests_oid_check CHECK (
        resolved_base_oid <> '' AND resolved_head_oid <> '' AND merge_base_oid <> ''
    ),
    CONSTRAINT pull_requests_state_check CHECK (state IN ('open', 'closed')),
    CONSTRAINT pull_requests_closed_pairs_check CHECK (
        (state = 'closed') = (closed_at IS NOT NULL)
        AND (state = 'closed') = (closed_by IS NOT NULL)
    ),
    CONSTRAINT pull_requests_version_check CHECK (version >= 1)
);

CREATE INDEX pull_requests_repository_created_at_idx
    ON pull_requests (repository_id, created_at DESC, id DESC);
CREATE INDEX pull_requests_repository_state_created_at_idx
    ON pull_requests (repository_id, state, created_at DESC, id DESC);
CREATE INDEX pull_requests_author_id_idx ON pull_requests (author_id);
CREATE INDEX pull_requests_head_repository_id_idx ON pull_requests (head_repository_id);
CREATE INDEX pull_requests_base_ref_idx ON pull_requests (repository_id, base_ref);
CREATE INDEX pull_requests_closed_by_idx ON pull_requests (closed_by);
