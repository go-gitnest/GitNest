-- W4.8 completes the phase-1 personal access token row with token kind,
-- expiry, and the selector used by fine-grained credentials. The original
-- migration remains immutable because it may already be applied.

ALTER TABLE personal_access_tokens
    ADD COLUMN kind TEXT NOT NULL DEFAULT 'classic',
    ADD COLUMN expires_at TIMESTAMPTZ,
    ADD COLUMN selector TEXT,
    ADD COLUMN selector_owner_id UUID REFERENCES users (id) ON DELETE CASCADE;

ALTER TABLE personal_access_tokens
    DROP CONSTRAINT personal_access_tokens_scopes_check,
    ADD CONSTRAINT personal_access_tokens_kind_check
        CHECK (kind IN ('classic', 'fine_grained')),
    ADD CONSTRAINT personal_access_tokens_selector_check
        CHECK (
            (kind = 'classic' AND selector IS NULL AND selector_owner_id IS NULL)
            OR
            (kind = 'fine_grained' AND selector IN
                ('all_user_repositories', 'selected_repositories', 'owner'))
        ),
    ADD CONSTRAINT personal_access_tokens_scopes_check
        CHECK (
            kind = 'fine_grained'
            OR (
                scopes <@ ARRAY[
                    'repo', 'repo:status', 'repo_deployment', 'public_repo',
                    'repo:invite', 'security_events', 'admin:repo_hook',
                    'write:repo_hook', 'read:repo_hook', 'admin:org',
                    'write:org', 'read:org', 'manage_runners:org',
                    'self:runner', 'workflow', 'user', 'read:user',
                    'user:email', 'user:follow', 'delete_repo',
                    'write:discussion', 'read:discussion', 'admin:public_key',
                    'write:public_key', 'read:public_key', 'admin:gpg_key',
                    'write:gpg_key', 'read:gpg_key', 'notifications', 'gist',
                    'codespace', 'copilot', 'packages', 'read:packages',
                    'write:packages', 'delete:packages'
                ]::TEXT[]
                AND array_length(scopes, 1) >= 1
            )
        );

CREATE INDEX personal_access_tokens_selector_owner_idx
    ON personal_access_tokens (selector_owner_id)
    WHERE selector_owner_id IS NOT NULL;

CREATE TABLE fine_grained_token_permissions (
    token_id      UUID NOT NULL REFERENCES personal_access_tokens (id) ON DELETE CASCADE,
    resource      TEXT NOT NULL,
    level         TEXT NOT NULL,
    repository_id UUID REFERENCES repositories (id) ON DELETE CASCADE,
    owner_id      UUID REFERENCES users (id) ON DELETE CASCADE,

    CONSTRAINT fine_grained_token_permissions_level_check
        CHECK (level IN ('read', 'write', 'admin')),
    CONSTRAINT fine_grained_token_permissions_target_check
        CHECK (repository_id IS NOT NULL OR owner_id IS NOT NULL OR resource = 'contents')
);

CREATE INDEX fine_grained_token_permissions_token_idx
    ON fine_grained_token_permissions (token_id);
CREATE INDEX fine_grained_token_permissions_repository_idx
    ON fine_grained_token_permissions (repository_id)
    WHERE repository_id IS NOT NULL;
CREATE INDEX fine_grained_token_permissions_owner_idx
    ON fine_grained_token_permissions (owner_id)
    WHERE owner_id IS NOT NULL;
