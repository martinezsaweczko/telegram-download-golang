-- +goose NO TRANSACTION
-- +goose Up

-- Adds 'evicted': a done document whose file retention deleted to keep the
-- storage below its threshold. Its stored_path is cleared; it is never
-- requeued, so it is not downloaded again. Appending a value at the end of
-- an ENUM keeps existing values and changes no row.
ALTER TABLE documents
    MODIFY COLUMN status ENUM ('queued', 'downloading', 'done', 'skipped', 'failed', 'evicted') NOT NULL DEFAULT 'queued';
