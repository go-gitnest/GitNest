-- Organizations, direct membership, and organization-owned repository metadata.
--
-- Rollback limit: additive. Older binaries continue to use user-owned
-- repositories. Dropping these tables and the organization repository column
-- loses organization data and is therefore not a useful rollback after use.

CREATE TABLE organizations (
    id UUID PRIMARY KEY,
    login TEXT NOT NULL,
    login_folded TEXT NOT NULL,
    display_name TEXT NOT NULL DEFAULT '',
    avatar_url TEXT NOT NULL DEFAULT '',
    bio TEXT NOT NULL DEFAULT '',
    location TEXT NOT NULL DEFAULT '',
    website TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT organizations_login_key UNIQUE (login_folded),
    CONSTRAINT organizations_login_length_check CHECK (char_length(login) BETWEEN 1 AND 39),
    CONSTRAINT organizations_login_folded_matches CHECK (login_folded = lower(login)),
    CONSTRAINT organizations_display_name_check CHECK (char_length(display_name) <= 255),
    CONSTRAINT organizations_avatar_url_check CHECK (char_length(avatar_url) <= 2048),
    CONSTRAINT organizations_bio_check CHECK (char_length(bio) <= 65536),
    CONSTRAINT organizations_location_check CHECK (char_length(location) <= 255),
    CONSTRAINT organizations_website_check CHECK (char_length(website) <= 2048)
);

CREATE TABLE organization_members (
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (organization_id, user_id),
    CONSTRAINT organization_members_role_check CHECK (role IN ('owner', 'member'))
);
CREATE INDEX organization_members_user_id_idx ON organization_members(user_id);
CREATE INDEX organization_members_org_role_idx ON organization_members(organization_id, role);

ALTER TABLE repositories ADD COLUMN organization_id UUID REFERENCES organizations(id) ON DELETE CASCADE;
ALTER TABLE repositories DROP CONSTRAINT repositories_owner_name_folded_key;
CREATE UNIQUE INDEX repositories_user_name_folded_idx
    ON repositories(owner_id, name_folded) WHERE organization_id IS NULL;
CREATE UNIQUE INDEX repositories_organization_name_folded_idx
    ON repositories(organization_id, name_folded) WHERE organization_id IS NOT NULL;
CREATE INDEX repositories_organization_updated_idx
    ON repositories(organization_id, updated_at DESC, id DESC)
    WHERE organization_id IS NOT NULL;

ALTER TABLE audit_events DROP CONSTRAINT audit_events_scope_type_check;
ALTER TABLE audit_events ADD CONSTRAINT audit_events_scope_type_check
    CHECK (scope_type IN ('instance', 'account', 'repository', 'organization', 'issue', 'comment', 'label', 'milestone'));
