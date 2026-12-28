-- Additive. Older binaries ignore mentions and default closing intent to
-- false. Rolling back the application leaves both derived sets in place,
-- but writes through an older binary will need re-parsing on upgrade.
ALTER TABLE issue_references ADD COLUMN is_closing BOOLEAN NOT NULL DEFAULT FALSE;

-- Current mention recipients for W2.13. This is not a delivery grant:
-- fan-out must check repository access again. Retention follows the source
-- text, including removal on comment soft deletion in the same transaction.
CREATE TABLE issue_mentions (
    id                UUID PRIMARY KEY,
    source_issue_id   UUID NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    source_comment_id UUID REFERENCES issue_comments(id) ON DELETE CASCADE,
    user_id           UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT issue_mentions_source_user_key
        UNIQUE NULLS NOT DISTINCT (source_issue_id, source_comment_id, user_id)
);

-- Lookup by a non-null comment on edit or soft deletion.
CREATE INDEX issue_mentions_comment_idx ON issue_mentions (source_comment_id)
    WHERE source_comment_id IS NOT NULL;
CREATE INDEX issue_mentions_user_idx ON issue_mentions (user_id);
