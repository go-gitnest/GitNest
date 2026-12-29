-- Keep the W3.12 merge-commit default for new and existing repositories.
-- Rollback limit: W3.12 can read the final merge OIDs and still write merge
-- commits. It ignores the allowed-methods policy and cannot preserve method
-- metadata when reconciling a W3.13 journal.
ALTER TABLE repositories
    ADD COLUMN allow_merge_commit BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN allow_squash_merge BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN allow_rebase_merge BOOLEAN NOT NULL DEFAULT FALSE;

-- A merged row without a method is a W3.12 merge commit. The reader handles
-- existing rows and pending journals without a migration-time backfill.
ALTER TABLE pull_requests
    ADD COLUMN merge_method TEXT,
    ADD COLUMN replayed_commit_oids TEXT[],
    ADD CONSTRAINT pull_requests_merge_method_check CHECK (
        merge_method IS NULL OR (state = 'merged' AND merge_method IN ('merge', 'squash', 'rebase'))
    ),
    ADD CONSTRAINT pull_requests_replayed_commits_check CHECK (
        (merge_method IS NOT DISTINCT FROM 'rebase') = (replayed_commit_oids IS NOT NULL)
        AND (replayed_commit_oids IS NULL OR (
            cardinality(replayed_commit_oids) > 0
            AND replayed_commit_oids[array_upper(replayed_commit_oids, 1)] IS NOT DISTINCT FROM merge_commit_oid
        ))
    );
