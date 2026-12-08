-- +goose NO TRANSACTION
-- +goose Up

-- Oldest done documents first: WHERE status = 'done'
-- ORDER BY downloaded_at, id.
CREATE INDEX ix_documents_status_downloaded ON documents (status, downloaded_at, id);
