-- Actions job graph and leases (W5.3).
-- Rollback limit: additive. A previous release ignores workflow_jobs and can
-- continue to serve workflow discovery and run admission. Dropping this table
-- is safe only after all job data has been intentionally discarded.

CREATE TABLE workflow_jobs (
    id                uuid PRIMARY KEY,
    run_id            uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    job_key           text NOT NULL,
    name              text NOT NULL DEFAULT '',
    needs             jsonb NOT NULL DEFAULT '[]'::jsonb
        CHECK (jsonb_typeof(needs) = 'array'),
    if_expression     text NOT NULL DEFAULT '',
    state             text NOT NULL DEFAULT 'queued'
        CHECK (state IN ('queued', 'in_progress', 'success', 'failure', 'skipped', 'cancelled')),
    runner_id         text NOT NULL DEFAULT '',
    attempt           integer NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    lease_expires_at  timestamptz,
    heartbeat_at      timestamptz,
    matrix_payload    jsonb NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(matrix_payload) = 'object'),
    error             text NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    started_at        timestamptz,
    completed_at      timestamptz,
    UNIQUE (run_id, job_key),
    CONSTRAINT workflow_jobs_key_check CHECK (job_key <> ''),
    CONSTRAINT workflow_jobs_lease_check CHECK (
        (state = 'in_progress' AND lease_expires_at IS NOT NULL AND heartbeat_at IS NOT NULL)
        OR (state <> 'in_progress')
    )
);

CREATE INDEX workflow_jobs_queue_idx
    ON workflow_jobs (state, created_at, id)
    WHERE state = 'queued';
CREATE INDEX workflow_jobs_run_idx ON workflow_jobs (run_id, created_at, id);
CREATE INDEX workflow_jobs_lease_idx
    ON workflow_jobs (lease_expires_at, id)
    WHERE state = 'in_progress';
