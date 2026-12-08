-- +goose NO TRANSACTION
-- +goose Up

-- At most one queued or running job per channel. active_channel_id is the
-- channel while the job is active and NULL afterwards; a unique index
-- allows any number of NULLs, so a second active job for a channel fails
-- with a duplicate key instead of a read followed by a write.
ALTER TABLE jobs
    ADD COLUMN active_channel_id BIGINT
        GENERATED ALWAYS AS (IF(status IN ('queued', 'running'), channel_id, NULL)) VIRTUAL,
    ADD UNIQUE KEY uq_jobs_active_channel (active_channel_id);
