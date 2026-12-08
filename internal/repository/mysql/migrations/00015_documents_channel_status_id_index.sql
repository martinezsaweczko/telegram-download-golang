-- +goose NO TRANSACTION
-- +goose Up

-- GET /documents?channel_id=&status=: a channel's documents in one status,
-- newest first.
CREATE INDEX ix_documents_channel_status_id ON documents (channel_id, status, id);
