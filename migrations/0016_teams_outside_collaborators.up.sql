-- Teams, nested team membership, repository grants, and outside-collaborator
-- invitations. Team deletion cascades members and grants and detaches children,
-- which is the documented effect of deleting a team.

CREATE TABLE teams (
    id UUID PRIMARY KEY,
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    slug TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    visibility TEXT NOT NULL DEFAULT 'secret',
    parent_team_id UUID REFERENCES teams(id) ON DELETE SET NULL,
    is_owners BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT teams_organization_id_slug_key UNIQUE (organization_id, slug),
    CONSTRAINT teams_visibility_check CHECK (visibility IN ('secret', 'closed')),
    CONSTRAINT teams_name_length_check CHECK (char_length(name) BETWEEN 1 AND 100),
    CONSTRAINT teams_description_length_check CHECK (char_length(description) <= 65536),
    CONSTRAINT teams_owners_slug_check CHECK (NOT is_owners OR slug = 'owners')
);
CREATE INDEX teams_organization_id_idx ON teams(organization_id);
CREATE INDEX teams_parent_team_id_idx ON teams(parent_team_id);

-- Organizations created by migration 0015 predate the managed team. A
-- deterministic UUID lets this forward migration backfill it without an
-- extension or application-generated value.
INSERT INTO teams(id, organization_id, name, slug, description, visibility, is_owners)
SELECT md5('gitnest:owners:' || o.id::text)::uuid, o.id, 'Owners', 'owners', 'Organization owners', 'secret', TRUE
FROM organizations o
ON CONFLICT (organization_id, slug) DO NOTHING;

CREATE TABLE team_members (
    team_id UUID NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (team_id, user_id),
    CONSTRAINT team_members_role_check CHECK (role IN ('member', 'maintainer'))
);
CREATE INDEX team_members_user_id_idx ON team_members(user_id);

INSERT INTO team_members(team_id, user_id, role)
SELECT t.id, m.user_id, 'maintainer'
FROM teams t JOIN organization_members m ON m.organization_id=t.organization_id
WHERE t.is_owners AND m.role='owner'
ON CONFLICT (team_id, user_id) DO UPDATE SET role='maintainer';

CREATE TABLE team_repository_grants (
    team_id UUID NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    repository_id UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    role TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (team_id, repository_id),
    CONSTRAINT team_repository_grants_role_check CHECK (role IN ('read', 'write', 'admin'))
);
CREATE INDEX team_repository_grants_repository_id_idx ON team_repository_grants(repository_id);

CREATE TABLE outside_collaborators (
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (organization_id, user_id)
);
CREATE INDEX outside_collaborators_user_id_idx ON outside_collaborators(user_id);

CREATE TABLE outside_collaborator_invitations (
    id UUID PRIMARY KEY,
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    repository_id UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL,
    token_hash BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    accepted_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ,
    CONSTRAINT outside_collaborator_invitations_role_check CHECK (role IN ('read', 'write', 'admin')),
    CONSTRAINT outside_collaborator_invitations_hash_check CHECK (octet_length(token_hash) = 32),
    CONSTRAINT outside_collaborator_invitations_expiry_check CHECK (expires_at > created_at)
);
CREATE UNIQUE INDEX outside_collaborator_invitations_token_hash_key ON outside_collaborator_invitations(token_hash);
CREATE INDEX outside_collaborator_invitations_live_idx ON outside_collaborator_invitations(token_hash) WHERE accepted_at IS NULL AND revoked_at IS NULL;

-- Fork authorization needs to resolve the upstream's explicit grants. The
-- relationship is metadata only here. Fork creation and listing remain owned by
-- the later repository/fork workstream.
ALTER TABLE repositories ADD COLUMN upstream_id UUID REFERENCES repositories(id) ON DELETE SET NULL;
CREATE INDEX repositories_upstream_id_idx ON repositories(upstream_id);
