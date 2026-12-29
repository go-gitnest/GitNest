-- Preserve the submitted decision and record the policy dismissal alongside it.
-- Rollback limit: additive. Earlier binaries can read and write reviews but
-- ignore dismissal metadata. Dropping these columns would lose dismissals.
ALTER TABLE reviews
    ADD COLUMN dismissed_at TIMESTAMPTZ,
    ADD COLUMN dismissal_reason TEXT,
    ADD COLUMN dismissal_actor_kind TEXT,
    ADD COLUMN dismissal_actor_id UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN dismissal_head_oid TEXT,
    ADD CONSTRAINT reviews_dismissal_check CHECK (
        (dismissed_at IS NULL AND dismissal_reason IS NULL AND dismissal_actor_kind IS NULL
            AND dismissal_actor_id IS NULL AND dismissal_head_oid IS NULL)
        OR (dismissed_at IS NOT NULL AND state = 'approved'
            AND dismissal_reason IS NOT DISTINCT FROM 'head_changed'
            AND dismissal_actor_kind IS NOT NULL AND dismissal_actor_kind IN ('user', 'admin', 'system')
            AND (dismissal_actor_kind <> 'system' OR dismissal_actor_id IS NULL)
            AND dismissal_head_oid IS NOT NULL AND dismissal_head_oid <> '' AND dismissal_head_oid <> head_oid)
    );
