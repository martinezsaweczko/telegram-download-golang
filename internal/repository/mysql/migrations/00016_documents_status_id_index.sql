-- +goose NO TRANSACTION
-- +goose Up

-- GET /documents?status=: documents in one status, newest first.
CREATE INDEX ix_documents_status_id ON documents (status, id);
