-- Keep every former address for the life of its source and the issue.
-- Older binaries can read the schema. Restoring one row per issue would
-- discard redirects after the second move and requires a backup restore.
ALTER TABLE issue_transfers DROP CONSTRAINT issue_transfers_issue_key;
CREATE INDEX issue_transfers_issue_idx ON issue_transfers (issue_id);
CREATE INDEX issue_transfers_actor_idx ON issue_transfers (actor_id);
CREATE INDEX issue_reactions_user_idx ON issue_reactions (user_id);

-- A prior destination being deleted must not erase another repository's
-- redirect. Resolution uses the issue's current repository.
ALTER TABLE issue_transfers
    DROP CONSTRAINT issue_transfers_destination_repository_id_fkey,
    ALTER COLUMN destination_repository_id DROP NOT NULL,
    ADD FOREIGN KEY (destination_repository_id) REFERENCES repositories(id) ON DELETE SET NULL;
