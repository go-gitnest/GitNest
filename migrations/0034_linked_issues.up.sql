-- Linked issues (W3.18): the relationship between a pull request and the
-- issues it names, however it came to name them.
--
-- One row per (pull request, issue) pair, addressed by (repository, number)
-- for the same reasons 0011 records for issue_references: the target may
-- not exist yet when a closing keyword is written, the number may belong
-- to a pull request rather than an issue, and numbers are never reused so
-- the pair is a stable identifier. Closing therefore joins the issues
-- table at merge time and only ever closes a row that is an open issue.
--
-- Three independent marks say how the relationship arose, because each is
-- withdrawn differently:
--
--   explicit         the sidebar link; removed only by an explicit unlink
--   closing_keyword  a closing keyword in the current pull-request body;
--                    removed by editing the keyword out of the body
--   referenced       any other mention in the current body, recorded so
--                    the cross-reference appears in both timelines without
--                    implying the issue will close
--
-- A row exists while at least one mark holds. Merging into the default
-- branch closes the open issues carrying explicit or closing_keyword,
-- subject to the merging actor holding write access in the issue's
-- repository; referenced alone never closes anything.
--
-- closed_at is set only when this pull request's merge is what closed the
-- issue. It is the once-only marker: an already-closed issue keeps a null
-- closed_at here (this merge did not close it), and a reopened issue is
-- not closed again by a duplicate or reconciled merge.
--
-- Existing pull-request bodies are not re-parsed by this migration. Same
-- repository closing keywords are re-derived from the body inside the
-- merge transaction, and the full set is recorded on the next body edit,
-- matching how 0011 left existing text to be indexed on its next save.
--
-- Rollback limit: additive. Earlier binaries ignore this table and merges
-- through them close nothing; dropping it loses the recorded links.

CREATE TABLE linked_issues (
    id                  UUID PRIMARY KEY,
    pull_request_id     UUID NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    issue_repository_id UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    issue_number        BIGINT NOT NULL,
    explicit            BOOLEAN NOT NULL DEFAULT FALSE,
    closing_keyword     BOOLEAN NOT NULL DEFAULT FALSE,
    referenced          BOOLEAN NOT NULL DEFAULT FALSE,
    created_by          UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    closed_at           TIMESTAMPTZ,

    CONSTRAINT linked_issues_issue_number_check CHECK (issue_number >= 1),
    CONSTRAINT linked_issues_mark_check CHECK (explicit OR closing_keyword OR referenced),
    CONSTRAINT linked_issues_pull_request_issue_key
        UNIQUE (pull_request_id, issue_repository_id, issue_number)
);

-- The issue side: "which pull requests name this issue", which is what the
-- issue timeline and the closing sweep read. The unique constraint's index
-- serves the pull-request side.
CREATE INDEX linked_issues_issue_idx
    ON linked_issues (issue_repository_id, issue_number, created_at);
CREATE INDEX linked_issues_created_by_idx ON linked_issues (created_by);
