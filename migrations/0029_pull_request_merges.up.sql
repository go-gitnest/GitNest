-- Persist merge results and journal each publication across the Git/SQL boundary.
-- Rollback limit: earlier binaries can still read and write open and closed
-- rows. They do not recognize merged rows or pending publications.
ALTER TABLE pull_requests
    ADD COLUMN merge_commit_oid TEXT,
    ADD COLUMN merged_by UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN merged_at TIMESTAMPTZ,
    ADD COLUMN pending_merge JSONB,
    DROP CONSTRAINT pull_requests_state_check,
    ADD CONSTRAINT pull_requests_state_check CHECK (state IN ('open', 'closed', 'merged')),
    ADD CONSTRAINT pull_requests_merged_check CHECK (
        (state = 'merged') = (merge_commit_oid IS NOT NULL)
        AND (state = 'merged') = (merged_at IS NOT NULL)
        AND (state = 'merged' OR merged_by IS NULL)
        AND (state <> 'merged' OR NOT draft)
        AND (pending_merge IS NULL OR (state = 'open' AND NOT draft))
    );
