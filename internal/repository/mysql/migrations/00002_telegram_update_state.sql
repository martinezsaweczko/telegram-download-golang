-- +goose NO TRANSACTION
-- +goose Up

-- Common update state per Telegram user (gotd updates.StateStorage). pts,
-- qts and seq are int32 in the Telegram API; date_unix is a Unix time, kept
-- in BIGINT so it never overflows.
CREATE TABLE telegram_update_state (
    user_id    BIGINT      NOT NULL,
    pts        INT         NOT NULL,
    qts        INT         NOT NULL,
    date_unix  BIGINT      NOT NULL,
    seq        INT         NOT NULL,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    PRIMARY KEY (user_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;
