-- An issue keeps its thread and subscriptions when it moves repositories.
-- The public thread identifier is separate from the internal issue UUID.
CREATE TABLE notification_threads (
    issue_id UUID PRIMARY KEY REFERENCES issues(id) ON DELETE CASCADE,
    public_id TEXT NOT NULL UNIQUE,
    CONSTRAINT notification_threads_public_id_check CHECK (public_id ~ '^[A-Za-z0-9_-]{22}$')
);

CREATE TABLE thread_subscriptions (
    issue_id UUID NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    mode TEXT NOT NULL DEFAULT 'participating',
    is_muted BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (issue_id, user_id),
    CONSTRAINT thread_subscriptions_mode_check CHECK (mode IN ('participating', 'all', 'ignore'))
);
CREATE INDEX thread_subscriptions_user_idx ON thread_subscriptions (user_id);

-- Only event metadata is stored. The title and address come from the current
-- issue, after checking read access to both its current and event repositories.
-- Records expire with the account, issue or event repository. Time-based
-- retention is phase 8. Older binaries can leave the new tables in place.
CREATE TABLE notifications (
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    issue_id UUID NOT NULL REFERENCES notification_threads(issue_id) ON DELETE CASCADE,
    repository_id UUID NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    event_id UUID NOT NULL,
    event_version INTEGER NOT NULL DEFAULT 0,
    action TEXT NOT NULL,
    reason TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    read_at TIMESTAMPTZ,
    PRIMARY KEY (user_id, action, event_id, event_version),
    CONSTRAINT notifications_event_version_check CHECK (event_version >= 0),
    CONSTRAINT notifications_action_check CHECK (action IN (
        'issue.created', 'issue.closed', 'issue.reopened', 'issue.transferred',
        'comment.created', 'issue.mentioned', 'comment.mentioned'
    )),
    CONSTRAINT notifications_reason_check CHECK (reason IN (
        'author', 'assigned', 'mentioned', 'commented', 'subscribed', 'review-requested'
    ))
);
CREATE INDEX notifications_issue_idx ON notifications (issue_id);
CREATE INDEX notifications_repository_idx ON notifications (repository_id);
CREATE INDEX notifications_user_thread_created_idx
    ON notifications (user_id, issue_id, created_at DESC, event_id DESC);
