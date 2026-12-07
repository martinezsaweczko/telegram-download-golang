-- +goose NO TRANSACTION
-- +goose Up

-- Subscribed channels. Joining is an explicit user action: a row here only
-- records a channel the account can already read. The access hash lives in
-- telegram_channel_access_hashes only.
--   mime_filter: comma-separated MIME types to download, matched client-side.
--   backfill_cursor_message_id: oldest message ID the backfill has reached;
--     NULL until a backfill starts.
-- Callers truncate to the column size (in characters):
--   username 64 (Telegram allows 32), title 255 (Telegram allows 128).
CREATE TABLE channels (
    channel_id                 BIGINT        NOT NULL,
    username                   VARCHAR(64)   NULL,
    title                      VARCHAR(255)  NOT NULL,
    mime_filter                VARCHAR(1024) NOT NULL DEFAULT 'application/pdf',
    enabled                    BOOLEAN       NOT NULL DEFAULT TRUE,
    backfill_cursor_message_id BIGINT        NULL,
    created_at                 DATETIME(6)   NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at                 DATETIME(6)   NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    PRIMARY KEY (channel_id),
    -- Usernames move between channels, so this is not unique.
    KEY ix_channels_username (username),
    CONSTRAINT chk_channels_mime_filter CHECK (mime_filter <> ''),
    CONSTRAINT chk_channels_backfill_cursor CHECK (backfill_cursor_message_id IS NULL OR backfill_cursor_message_id > 0)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;
