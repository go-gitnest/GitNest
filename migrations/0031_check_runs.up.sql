-- Check runs belong to a pull request and, through it, its base repository.
-- Retain runs for the PR's lifetime so required names survive a head change.
-- Rollback limit: additive. Earlier binaries ignore the table. Dropping it
-- would discard check results and their required flags.
CREATE TABLE check_runs (
    id              UUID PRIMARY KEY,
    pull_request_id UUID NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    name            TEXT NOT NULL,
    head_oid        TEXT NOT NULL,
    status          TEXT NOT NULL,
    conclusion      TEXT,
    details_url     TEXT NOT NULL DEFAULT '',
    is_required     BOOLEAN NOT NULL DEFAULT FALSE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp(),

    CONSTRAINT check_runs_pull_request_id_head_oid_name_key UNIQUE (pull_request_id, head_oid, name),
    CONSTRAINT check_runs_name_check CHECK (length(name) BETWEEN 1 AND 256),
    CONSTRAINT check_runs_head_oid_check CHECK (head_oid ~ '^[0-9a-f]{40,128}$'),
    CONSTRAINT check_runs_status_check CHECK (status IN ('queued', 'in_progress', 'completed')),
    CONSTRAINT check_runs_conclusion_check CHECK (
        (status = 'completed') = (conclusion IS NOT NULL)
        AND (conclusion IS NULL OR conclusion IN (
            'success', 'failure', 'neutral', 'cancelled', 'skipped', 'timed_out', 'action_required', 'stale'
        ))
    ),
    CONSTRAINT check_runs_details_url_check CHECK (length(details_url) <= 2048)
);

-- Find required names across all recorded heads without reading optional runs.
CREATE INDEX check_runs_pull_request_id_name_idx ON check_runs (pull_request_id, name) WHERE is_required;
