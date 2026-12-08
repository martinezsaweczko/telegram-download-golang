-- +goose NO TRANSACTION
-- +goose Up

-- The storage root this database uses. root_key is the random root ID in the
-- root's marker file, written by -storage-init-root; it is not a Telegram ID.
-- A single row (id = 1), inserted once and never replaced, so a different
-- mount, or a database pointed at another storage, is refused at startup.
CREATE TABLE storage_roots (
    id         TINYINT UNSIGNED NOT NULL DEFAULT 1,
    root_key   CHAR(32)         NOT NULL,
    created_at DATETIME(6)      NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    CONSTRAINT chk_storage_roots_single CHECK (id = 1),
    CONSTRAINT chk_storage_roots_root_key CHECK (REGEXP_LIKE(root_key, '^[0-9a-f]{32}$', 'c'))
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin;
