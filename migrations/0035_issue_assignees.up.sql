-- Issue assignees (W2.5b).
--
-- # The eligibility rule is stricter than the parity line, on purpose
--
-- The parity checklist says "multiple assignees limited to users with current
-- read access". The maintainer's decision narrows that: only an account with
-- an **explicit** grant may be assigned — the repository owner, a direct
-- collaborator, an organization member, or a member of a team granted the
-- repository (including explicit access inherited through a fork's upstream
-- chain). A stranger who can merely read a public repository is **not**
-- assignable. The predicate lives in `internal/assignees` and mirrors the
-- explicit half of the repository permission decision; public visibility is
-- deliberately absent from it.
--
-- # Revocation removes the assignment, and restoration does not restore it
--
-- When explicit access is revoked, the assignment row is deleted in the same
-- transaction as the revocation and an `issue.unassigned` record is written
-- to the ledger, which is what the issue timeline projects. Granting access
-- again does not resurrect the row: there is no tombstone to resurrect from,
-- so re-assignment is a fresh, recorded act.
--
-- # The join table has no surrogate identifier
--
-- The same exception `issue_labels` makes (0009): an assignment is the fact
-- that one account is responsible for one issue, so the composite primary key
-- is the uniqueness constraint and the issue-direction index in one.
-- `assigned_by` is attribution, not identity, and is nulled rather than
-- cascaded when the assigner's account is deleted, so the assignment itself
-- survives. Deleting the assignee's account cascades the assignment away:
-- there is nobody left to be responsible.

CREATE TABLE issue_assignees (
    issue_id    UUID        NOT NULL REFERENCES issues (id) ON DELETE CASCADE,
    user_id     UUID        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    assigned_by UUID        REFERENCES users (id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    PRIMARY KEY (issue_id, user_id)
);

-- The reverse lookup — "issues assigned to me", and the list filter by
-- assignee. The primary key covers the issue direction, so this is the other
-- one and it is used.
CREATE INDEX issue_assignees_user_id_idx ON issue_assignees (user_id);

-- # Retention
--
-- An assignment is bounded by its issue and its account, both of which
-- cascade. There is no time-based window: an assignment lasts until it is
-- removed or the access behind it is revoked.
--
-- # Rollback
--
-- Additive. The previous release does not read this table; dropping it loses
-- the assignments and nothing else.
