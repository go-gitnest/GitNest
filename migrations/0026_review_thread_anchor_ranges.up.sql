-- The existing line column is the inclusive end. A null start preserves the
-- single-line anchors and fingerprints written by earlier versions.
-- Rollback limit: additive. Earlier binaries read the end line of a range.
ALTER TABLE review_threads ADD COLUMN start_line INTEGER,
    ADD CONSTRAINT review_threads_anchor_range_check
    CHECK (start_line BETWEEN 1 AND line);
