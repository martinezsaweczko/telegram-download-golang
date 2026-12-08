-- +goose NO TRANSACTION
-- +goose Up

-- The newest gap job across channels, for the live watch's global gap
-- budget.
CREATE INDEX idx_jobs_origin_created ON jobs (origin, created_at);
