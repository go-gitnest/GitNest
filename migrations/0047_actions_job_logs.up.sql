-- W5.11 job logs are scoped to a job and its lease attempt. Deleting the
-- workflow run cascades through its jobs, log positions, steps, and chunks.
-- Rollback limit: an older binary ignores these additive tables and column.

ALTER TABLE workflow_jobs
    ADD COLUMN execution_conclusion text NOT NULL DEFAULT '';

CREATE TABLE job_log_state (
    job_id      uuid PRIMARY KEY REFERENCES workflow_jobs(id) ON DELETE CASCADE,
    byte_count  bigint NOT NULL DEFAULT 0 CHECK (byte_count BETWEEN 0 AND 52428800),
    truncated   boolean NOT NULL DEFAULT false
);

CREATE TABLE job_log_steps (
    job_id      uuid NOT NULL REFERENCES job_log_state(job_id) ON DELETE CASCADE,
    attempt     integer NOT NULL CHECK (attempt > 0),
    step_index  integer NOT NULL CHECK (step_index >= 0),
    step_id     text NOT NULL,
    step_name   text NOT NULL,
    start_offset bigint NOT NULL CHECK (start_offset >= 0),
    end_offset   bigint CHECK (end_offset >= start_offset),
    conclusion   text NOT NULL DEFAULT '',
    PRIMARY KEY (job_id, attempt, step_index)
);

CREATE UNIQUE INDEX job_log_steps_open_idx ON job_log_steps (job_id) WHERE end_offset IS NULL;

CREATE TABLE job_logs (
    job_id      uuid NOT NULL,
    attempt     integer NOT NULL,
    step_index  integer NOT NULL,
    byte_offset bigint NOT NULL CHECK (byte_offset >= 0),
    data        bytea NOT NULL CHECK (octet_length(data) BETWEEN 1 AND 32768),
    PRIMARY KEY (job_id, byte_offset),
    FOREIGN KEY (job_id, attempt, step_index)
        REFERENCES job_log_steps(job_id, attempt, step_index) ON DELETE CASCADE
);
