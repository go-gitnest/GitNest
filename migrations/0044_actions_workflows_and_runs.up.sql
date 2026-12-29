-- Actions workflow revisions and durable event admission.
-- A workflow row is immutable by revision.  A run request is the retry-safe
-- boundary between event receipt and run creation.

CREATE TABLE workflows (
    id              uuid PRIMARY KEY,
    repository_id   uuid NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    path            text NOT NULL CHECK (path LIKE '.github/workflows/%' AND (path LIKE '%.yml' OR path LIKE '%.yaml')),
    commit_sha      text NOT NULL CHECK (length(commit_sha) BETWEEN 7 AND 128),
    definition      jsonb NOT NULL CHECK (jsonb_typeof(definition) = 'object'),
    enabled         boolean NOT NULL DEFAULT true,
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (repository_id, path, commit_sha)
);

CREATE INDEX workflows_repository_path_idx ON workflows(repository_id, path, created_at DESC, id);

CREATE TABLE workflow_run_requests (
    id                  uuid PRIMARY KEY,
    workflow_id         uuid NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    repository_id       uuid NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    event_name          text NOT NULL CHECK (event_name IN ('push', 'pull_request', 'workflow_dispatch', 'repository_dispatch', 'schedule', 'release', 'tag')),
    idempotency_key     text NOT NULL CHECK (length(idempotency_key) BETWEEN 1 AND 512),
    actor_id            uuid REFERENCES users(id) ON DELETE SET NULL,
    ref                 text NOT NULL DEFAULT '',
    head_sha            text NOT NULL DEFAULT '',
    definition_sha      text NOT NULL,
    workflow_path       text NOT NULL,
    payload             jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(payload) = 'object' AND octet_length(payload::text) <= 65536),
    fork_no_secrets     boolean NOT NULL DEFAULT false,
    status              text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'creating', 'created', 'failed', 'skipped')),
    created_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workflow_id, idempotency_key)
);

CREATE INDEX workflow_run_requests_queue_idx ON workflow_run_requests(status, created_at, id);
CREATE INDEX workflow_run_requests_repository_idx ON workflow_run_requests(repository_id, created_at DESC, id);

CREATE TABLE workflow_runs (
    id                  uuid PRIMARY KEY,
    run_request_id      uuid NOT NULL UNIQUE REFERENCES workflow_run_requests(id) ON DELETE CASCADE,
    workflow_id         uuid NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    repository_id       uuid NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    event_name          text NOT NULL,
    head_sha            text NOT NULL DEFAULT '',
    definition_sha      text NOT NULL,
    workflow_path       text NOT NULL,
    fork_no_secrets     boolean NOT NULL DEFAULT false,
    status              text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'in_progress', 'completed', 'cancelled', 'skipped', 'failed')),
    created_at          timestamptz NOT NULL DEFAULT now(),
    started_at          timestamptz,
    completed_at        timestamptz
);

CREATE INDEX workflow_runs_repository_idx ON workflow_runs(repository_id, created_at DESC, id);
CREATE INDEX workflow_runs_queue_idx ON workflow_runs(status, created_at, id);
