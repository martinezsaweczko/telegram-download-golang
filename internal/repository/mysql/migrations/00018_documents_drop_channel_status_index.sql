-- +goose NO TRANSACTION
-- +goose Up

-- ix_documents_channel_status (channel_id, status, message_id) is replaced by
-- ix_documents_channel_status_id; no query orders a channel's documents by
-- message_id within a status, and the foreign key on channel_id is served by
-- the unique key's (channel_id, ...) prefix.
DROP INDEX ix_documents_channel_status ON documents;
