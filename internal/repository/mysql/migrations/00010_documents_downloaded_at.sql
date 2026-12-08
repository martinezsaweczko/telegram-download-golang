-- +goose NO TRANSACTION
-- +goose Up

-- When the file was renamed into place (UTC), set when a document becomes
-- done and kept when it is evicted. Retention evicts the oldest first.
ALTER TABLE documents
    ADD COLUMN downloaded_at DATETIME(6) NULL AFTER content_sha256;
