-- +goose NO TRANSACTION
-- +goose Up

-- Who created a job: 'manual' through the API, or 'gap' by the live watch to
-- recover channel messages the update stream missed. Gap jobs bypass the
-- manual backfill cooldown and do not count toward it.
ALTER TABLE jobs
    ADD COLUMN origin ENUM ('manual', 'gap') NOT NULL DEFAULT 'manual' AFTER kind;
