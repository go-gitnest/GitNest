-- Repository review policies and their required accounts.
-- Rollback limit: additive. Earlier binaries can run with these tables present.
-- Dropping the tables would discard configured review policies.
CREATE TABLE review_requirements (
    repository_id            UUID PRIMARY KEY REFERENCES repositories(id) ON DELETE CASCADE,
    minimum_approvals        BIGINT NOT NULL DEFAULT 0,
    author_counts            BOOLEAN NOT NULL DEFAULT FALSE,
    dismiss_stale_approvals  BOOLEAN NOT NULL DEFAULT FALSE,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT review_requirements_minimum_approvals_check CHECK (minimum_approvals >= 0)
);

CREATE TABLE review_requirement_reviewers (
    repository_id UUID NOT NULL REFERENCES review_requirements(repository_id) ON DELETE CASCADE,
    reviewer_id   UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,

    PRIMARY KEY (repository_id, reviewer_id)
);

CREATE INDEX review_requirement_reviewers_reviewer_id_idx ON review_requirement_reviewers (reviewer_id);
