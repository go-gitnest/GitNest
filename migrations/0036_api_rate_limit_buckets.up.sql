-- Shared API and Git credential rate-limit counters.
-- The bucket key is a one-way digest of a credential or source address.  The
-- raw credential is never persisted, and the row survives process restarts.
CREATE TABLE api_rate_limit_buckets (
    bucket_key         TEXT PRIMARY KEY,
    bucket_class       TEXT NOT NULL,
    window_started_at  TIMESTAMPTZ NOT NULL,
    used               INTEGER NOT NULL CHECK (used >= 0),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX api_rate_limit_buckets_updated_at_idx
    ON api_rate_limit_buckets (updated_at);
