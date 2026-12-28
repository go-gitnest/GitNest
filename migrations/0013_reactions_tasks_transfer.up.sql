-- W2.7 reactions, W2.9 transfer records. Both are additive and can be read by
-- an older binary after an upgrade.
CREATE TABLE issue_reactions (
    id UUID PRIMARY KEY,
    issue_id UUID REFERENCES issues(id) ON DELETE CASCADE,
    comment_id UUID REFERENCES issue_comments(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    emoji TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT issue_reactions_one_target_check CHECK ((issue_id IS NOT NULL) <> (comment_id IS NOT NULL)),
    CONSTRAINT issue_reactions_emoji_check CHECK (emoji IN ('+1','-1','laugh','hooray','confused','heart','rocket','eyes')),
    CONSTRAINT issue_reactions_issue_user_emoji_key UNIQUE (issue_id, user_id, emoji),
    CONSTRAINT issue_reactions_comment_user_emoji_key UNIQUE (comment_id, user_id, emoji)
);
CREATE INDEX issue_reactions_issue_idx ON issue_reactions(issue_id);
CREATE INDEX issue_reactions_comment_idx ON issue_reactions(comment_id);

CREATE TABLE issue_transfers (
    id UUID PRIMARY KEY,
    source_repository_id UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    source_number BIGINT NOT NULL,
    destination_repository_id UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    destination_number BIGINT NOT NULL,
    issue_id UUID NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    actor_id UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT issue_transfers_source_key UNIQUE (source_repository_id, source_number),
    CONSTRAINT issue_transfers_issue_key UNIQUE (issue_id)
);
CREATE INDEX issue_transfers_destination_idx ON issue_transfers(destination_repository_id, destination_number);
