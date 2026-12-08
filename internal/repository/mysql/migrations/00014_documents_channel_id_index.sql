-- +goose NO TRANSACTION
-- +goose Up

-- GET /documents?channel_id=: a channel's documents, newest first.
CREATE INDEX ix_documents_channel_id ON documents (channel_id, id);
