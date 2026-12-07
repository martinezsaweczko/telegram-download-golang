-- Migrations are forward-only and hold one statement each: MySQL commits DDL
-- implicitly, so a multi-statement file that fails part-way would leave
-- tables without a goose version row. Never edit an applied file; add one.
-- Timestamps are UTC (connections set time_zone='+00:00'). Telegram IDs are
-- BIGINT.

-- +goose NO TRANSACTION
-- +goose Up

-- Encrypted gotd session, one row per account key. ciphertext is a
-- secretbox value (version byte || nonce || sealed data || tag) bound to
-- "telegram-session:<account_key>". key_version copies the version byte only
-- to find rows still sealed under an old key during a rotation; Load trusts
-- the version byte inside the ciphertext, never this column.
CREATE TABLE telegram_sessions (
    account_key VARCHAR(64)      NOT NULL,
    ciphertext  MEDIUMBLOB       NOT NULL,
    key_version TINYINT UNSIGNED NOT NULL,
    created_at  DATETIME(6)      NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at  DATETIME(6)      NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_key),
    CONSTRAINT chk_telegram_sessions_key_version CHECK (key_version >= 1)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin;
