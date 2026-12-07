-- +goose NO TRANSACTION
-- +goose Up

-- Backfill jobs. A job walks a channel's history from to_message_id (or the
-- newest message when NULL) down to from_message_id (or the oldest when
-- NULL); cursor_message_id is the last message processed, for resuming.
-- started_at is set while a job runs and kept once it has run; requeueing a
-- 'running' job after a crash clears it. A job cancelled while queued has no
-- started_at.
-- Callers truncate last_error to 65535 bytes (TEXT).
CREATE TABLE jobs (
    id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    kind              ENUM ('backfill') NOT NULL,
    channel_id        BIGINT          NOT NULL,
    status            ENUM ('queued', 'running', 'done', 'failed', 'cancelled') NOT NULL DEFAULT 'queued',
    from_message_id   BIGINT          NULL,
    to_message_id     BIGINT          NULL,
    cursor_message_id BIGINT          NULL,
    messages_scanned  INT UNSIGNED    NOT NULL DEFAULT 0,
    documents_queued  INT UNSIGNED    NOT NULL DEFAULT 0,
    documents_skipped INT UNSIGNED    NOT NULL DEFAULT 0,
    last_error        TEXT            NULL,
    created_at        DATETIME(6)     NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at        DATETIME(6)     NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    started_at        DATETIME(6)     NULL,
    finished_at       DATETIME(6)     NULL,
    PRIMARY KEY (id),
    -- Next queued job, and running jobs to requeue after a crash.
    KEY ix_jobs_status_id (status, id),
    -- A channel's jobs by creation time.
    KEY ix_jobs_channel_created (channel_id, created_at),
    CONSTRAINT fk_jobs_channel
        FOREIGN KEY (channel_id) REFERENCES channels (channel_id) ON DELETE RESTRICT,
    CONSTRAINT chk_jobs_range CHECK (from_message_id IS NULL OR to_message_id IS NULL OR from_message_id <= to_message_id),
    CONSTRAINT chk_jobs_from CHECK (from_message_id IS NULL OR from_message_id > 0),
    CONSTRAINT chk_jobs_to CHECK (to_message_id IS NULL OR to_message_id > 0),
    CONSTRAINT chk_jobs_cursor CHECK (cursor_message_id IS NULL OR cursor_message_id > 0),
    CONSTRAINT chk_jobs_started CHECK (
        (status = 'queued' AND started_at IS NULL)
        OR (status = 'running' AND started_at IS NOT NULL)
        OR status IN ('done', 'failed', 'cancelled')
    ),
    CONSTRAINT chk_jobs_finished CHECK ((status IN ('done', 'failed', 'cancelled')) = (finished_at IS NOT NULL))
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;
