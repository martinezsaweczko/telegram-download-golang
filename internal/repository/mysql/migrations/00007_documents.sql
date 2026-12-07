-- +goose NO TRANSACTION
-- +goose Up

-- One row per file. A live post and a backfill of the same message insert
-- the same (channel_id, message_id, document_id) and collide on the unique
-- key, so each file is downloaded once (INSERT ... ON DUPLICATE KEY UPDATE or
-- INSERT IGNORE, never read-then-write).
--   original_file_name: untrusted name from Telegram, for display only;
--     stored_path is built from IDs.
--   skip_reason: machine-readable code, e.g. noforwards_channel.
--   next_attempt_at: when a queued document becomes eligible (retry backoff).
--   content_sha256: hash verified before the file is renamed into place.
-- Callers truncate to the column size:
--   original_file_name 65535 bytes (TEXT), mime_type 255 characters,
--   last_error 65535 bytes (TEXT). skip_reason and stored_path are built by
--   the service and fit by construction.
CREATE TABLE documents (
    id                 BIGINT UNSIGNED  NOT NULL AUTO_INCREMENT,
    channel_id         BIGINT           NOT NULL,
    message_id         BIGINT           NOT NULL,
    document_id        BIGINT           NOT NULL,
    original_file_name TEXT             NULL,
    mime_type          VARCHAR(255)     NOT NULL,
    size_bytes         BIGINT           NOT NULL,
    status             ENUM ('queued', 'downloading', 'done', 'skipped', 'failed') NOT NULL DEFAULT 'queued',
    skip_reason        VARCHAR(64)      NULL,
    attempts           INT UNSIGNED     NOT NULL DEFAULT 0,
    last_error         TEXT             NULL,
    next_attempt_at    DATETIME(6)      NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    stored_path        VARCHAR(1024)    NULL,
    content_sha256     BINARY(32)       NULL,
    created_at         DATETIME(6)      NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at         DATETIME(6)      NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    -- Deduplication; its (channel_id, message_id) prefix also serves listing
    -- a channel's documents in message order.
    UNIQUE KEY uq_documents_channel_message_document (channel_id, message_id, document_id),
    -- Next queued document: WHERE status = 'queued' AND next_attempt_at <= ?
    -- ORDER BY next_attempt_at, id. Also finds 'downloading' rows to requeue
    -- after a crash.
    KEY ix_documents_status_next_attempt (status, next_attempt_at, id),
    -- A channel's documents filtered by status.
    KEY ix_documents_channel_status (channel_id, status, message_id),
    CONSTRAINT fk_documents_channel
        FOREIGN KEY (channel_id) REFERENCES channels (channel_id) ON DELETE RESTRICT,
    CONSTRAINT chk_documents_message_id CHECK (message_id > 0),
    CONSTRAINT chk_documents_size CHECK (size_bytes >= 0),
    CONSTRAINT chk_documents_skip_reason CHECK ((status = 'skipped') = (skip_reason IS NOT NULL)),
    CONSTRAINT chk_documents_done CHECK (status <> 'done' OR (stored_path IS NOT NULL AND content_sha256 IS NOT NULL))
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;
