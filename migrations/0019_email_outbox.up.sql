-- Durable e-mail delivery is additive. The previous release can continue to
-- serve notifications while this migration is applied. Removing these tables
-- loses pending delivery records and is therefore not a supported rollback.

CREATE TABLE user_email_settings (
    user_id UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    is_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    digest_mode TEXT NOT NULL DEFAULT 'off',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT user_email_settings_digest_mode_check CHECK (digest_mode IN ('off', 'daily'))
);

CREATE TABLE email_outbox (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    issue_id UUID NOT NULL REFERENCES notification_threads(issue_id) ON DELETE CASCADE,
    event_id UUID NOT NULL,
    event_version INTEGER NOT NULL DEFAULT 0,
    action TEXT NOT NULL,
    reason TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending',
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_error TEXT,
    locked_at TIMESTAMPTZ,
    sent_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT email_outbox_notification_fk
        FOREIGN KEY (user_id, action, event_id, event_version)
        REFERENCES notifications(user_id, action, event_id, event_version)
        ON DELETE CASCADE,
    CONSTRAINT email_outbox_state_check CHECK (state IN ('pending', 'sending', 'sent', 'failed', 'dead')),
    CONSTRAINT email_outbox_attempts_check CHECK (attempts >= 0),
    CONSTRAINT email_outbox_event_version_check CHECK (event_version >= 0),
    CONSTRAINT email_outbox_unique_notification_key UNIQUE (user_id, action, event_id, event_version)
);

CREATE INDEX email_outbox_due_idx
    ON email_outbox (next_attempt_at, created_at)
    WHERE state IN ('pending', 'failed');
CREATE INDEX email_outbox_user_state_idx
    ON email_outbox (user_id, state, next_attempt_at, created_at);
CREATE INDEX email_outbox_issue_idx ON email_outbox (issue_id);
