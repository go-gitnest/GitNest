-- Keep the close timestamp when the closing account's foreign key is cleared.
-- Rollback limit: the previous binary can read a missing closing actor.
-- Reinstating the old check would require a closing actor on any detached rows.

ALTER TABLE pull_requests
    DROP CONSTRAINT pull_requests_closed_pairs_check,
    ADD CONSTRAINT pull_requests_closed_pairs_check CHECK (
        (state = 'closed') = (closed_at IS NOT NULL)
        AND (state = 'closed' OR closed_by IS NULL)
    );
