-- Track which authority suspended the installation. A target owner can
-- resume an app suspension, while the app cannot resume an owner suspension.
ALTER TABLE app_installations
    ADD COLUMN suspended_by_app BOOLEAN NOT NULL DEFAULT FALSE,
    ADD CONSTRAINT app_installations_suspension_actor_check
        CHECK (suspended_at IS NOT NULL OR NOT suspended_by_app);

-- App issue attribution is distinct from a user actor.
ALTER TABLE issues
    ADD COLUMN closed_by_app_id UUID REFERENCES apps (id) ON DELETE SET NULL,
    DROP CONSTRAINT issues_closed_pairs_check,
    ADD CONSTRAINT issues_closed_pairs_check CHECK (
        (state = 'closed') = (closed_at IS NOT NULL) AND
        (state = 'closed' OR (closed_by IS NULL AND closed_by_app_id IS NULL)) AND
        (closed_by IS NULL OR closed_by_app_id IS NULL)
    );

CREATE INDEX issues_author_app_idx ON issues (author_app_id) WHERE author_app_id IS NOT NULL;
CREATE INDEX issues_closed_by_app_idx ON issues (closed_by_app_id) WHERE closed_by_app_id IS NOT NULL;

-- An owner selector may name a user or an organization. The credential
-- service checks either owner on creation, and evaluates current ownership
-- and the user's current grant on every request.
ALTER TABLE personal_access_tokens DROP CONSTRAINT personal_access_tokens_selector_owner_id_fkey;
ALTER TABLE fine_grained_token_permissions
    DROP CONSTRAINT fine_grained_token_permissions_owner_id_fkey,
    DROP CONSTRAINT fine_grained_token_permissions_target_check;
