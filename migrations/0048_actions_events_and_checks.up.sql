-- Rollback limit: additive. Older binaries can still write push and PR events
-- and submit pull-request checks. Actions event discovery and publication
-- require the new worker.
CREATE TABLE workflow_events (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    repository_id       uuid NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    head_repository_id  uuid NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    event_name          text NOT NULL CHECK (event_name IN ('push', 'pull_request')),
    idempotency_key     text NOT NULL,
    actor_id            uuid REFERENCES users(id) ON DELETE SET NULL,
    action              text NOT NULL DEFAULT '',
    ref                 text NOT NULL,
    base_ref            text NOT NULL DEFAULT '',
    before_sha          text NOT NULL,
    head_sha            text NOT NULL,
    payload             jsonb NOT NULL CHECK (jsonb_typeof(payload) = 'object' AND octet_length(payload::text) <= 65536),
    lease_until         timestamptz NOT NULL DEFAULT '-infinity',
    created_at          timestamptz NOT NULL DEFAULT statement_timestamp(),
    UNIQUE (repository_id, event_name, idempotency_key)
);

CREATE INDEX workflow_events_ready_idx ON workflow_events (lease_until, created_at, id);
CREATE INDEX workflow_events_head_repository_id_idx ON workflow_events (head_repository_id);
CREATE INDEX workflow_events_actor_id_idx ON workflow_events (actor_id);

CREATE TABLE workflow_event_failures (
    id                  uuid PRIMARY KEY,
    repository_id       uuid NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    event_name          text NOT NULL,
    idempotency_key     text NOT NULL,
    actor_id            uuid REFERENCES users(id) ON DELETE SET NULL,
    ref                 text NOT NULL,
    head_sha            text NOT NULL,
    payload             jsonb NOT NULL CHECK (jsonb_typeof(payload) = 'object' AND octet_length(payload::text) <= 65536),
    error               text NOT NULL CHECK (octet_length(error) <= 2048),
    created_at          timestamptz NOT NULL,
    UNIQUE (repository_id, event_name, idempotency_key)
);

CREATE INDEX workflow_event_failures_actor_id_idx ON workflow_event_failures (actor_id);

-- Each push outbox row represents a verified command in the receive-pack
-- journal. Keep the commit and ref from that command, since webhook text
-- can be redacted. This copies the event before the journal is deleted in
-- the same transaction, including when a worker reconciles a crashed push.
CREATE FUNCTION enqueue_workflow_push() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO workflow_events (repository_id, head_repository_id, event_name, idempotency_key,
        actor_id, ref, before_sha, head_sha, payload)
    SELECT NEW.repository_id, NEW.repository_id, 'push', NEW.change_key, u.id,
        cmd->>'Ref', cmd->>'OldValue', cmd->>'NewValue', convert_from(NEW.payload, 'UTF8')::jsonb
    FROM webhook_push_journal j
    CROSS JOIN LATERAL jsonb_array_elements(j.commands) AS cmd
    LEFT JOIN users u ON u.id = j.sender_id
    WHERE j.repository_id = NEW.repository_id AND j.id::text || ':' || (cmd->>'Ref') = NEW.change_key
        AND (cmd->>'Ref' LIKE 'refs/heads/%' OR cmd->>'Ref' LIKE 'refs/tags/%')
        AND cmd->>'NewValue' !~ '^0+$'
    ON CONFLICT (repository_id, event_name, idempotency_key) DO NOTHING;
    RETURN NEW;
END;
$$;

CREATE TRIGGER webhook_events_workflow_push
    AFTER INSERT ON webhook_events FOR EACH ROW WHEN (NEW.name = 'push')
    EXECUTE FUNCTION enqueue_workflow_push();

-- A fork workflow can run in the base repository with its fork restrictions.
-- Keep its definition out of the base's manual and repository dispatch lookup.
ALTER TABLE workflows ADD COLUMN fork_only boolean NOT NULL DEFAULT false;

ALTER TABLE workflow_runs ADD COLUMN checks_reported_completion_at timestamptz;
CREATE INDEX workflow_runs_pending_check_report_idx ON workflow_runs (completed_at, id)
    WHERE completed_at IS NOT NULL AND checks_reported_completion_at IS DISTINCT FROM completed_at
        AND status IN ('completed', 'failed', 'cancelled', 'skipped');

-- Manual reports keep their PR scope. Actions reports belong to the repository
-- and commit, so a PR can see checks that completed before it reached that head.
ALTER TABLE check_runs
    ALTER COLUMN pull_request_id DROP NOT NULL,
    ADD COLUMN repository_id uuid REFERENCES repositories(id) ON DELETE CASCADE,
    ADD COLUMN head_repository_id uuid REFERENCES repositories(id) ON DELETE CASCADE,
    ADD COLUMN workflow_run_id uuid,
    ADD COLUMN workflow_completed_at timestamptz,
    ADD COLUMN summary text NOT NULL DEFAULT '' CHECK (octet_length(summary) <= 4096),
    ADD COLUMN annotations jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (
        jsonb_typeof(annotations) = 'array' AND octet_length(annotations::text) <= 32768),
    ADD CONSTRAINT check_runs_scope_check CHECK (
        (pull_request_id IS NOT NULL AND repository_id IS NULL AND head_repository_id IS NULL
            AND workflow_run_id IS NULL AND workflow_completed_at IS NULL)
        OR (pull_request_id IS NULL AND repository_id IS NOT NULL AND head_repository_id IS NOT NULL
            AND workflow_run_id IS NOT NULL AND workflow_completed_at IS NOT NULL AND status = 'completed' AND NOT is_required)
    );

CREATE UNIQUE INDEX check_runs_repository_head_name_idx ON check_runs (repository_id, head_repository_id, head_oid, name)
    WHERE repository_id IS NOT NULL;

CREATE INDEX check_runs_head_repository_id_idx ON check_runs (head_repository_id) WHERE head_repository_id IS NOT NULL;
