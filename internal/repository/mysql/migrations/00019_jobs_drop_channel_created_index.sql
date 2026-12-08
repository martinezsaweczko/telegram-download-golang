-- +goose NO TRANSACTION
-- +goose Up

-- ix_jobs_channel_created (channel_id, created_at) is replaced by
-- ix_jobs_channel_id: no query orders jobs by created_at, and EXPLAIN showed
-- the optimizer choosing it for GET /jobs?channel_id= with a filesort. The
-- foreign key on channel_id is served by ix_jobs_channel_id.
DROP INDEX ix_jobs_channel_created ON jobs;
