-- +goose NO TRANSACTION
-- +goose Up

-- GET /jobs?channel_id= (with or without status): a channel's jobs, newest
-- first.
CREATE INDEX ix_jobs_channel_id ON jobs (channel_id, id);
