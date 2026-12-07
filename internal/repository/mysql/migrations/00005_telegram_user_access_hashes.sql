-- +goose NO TRANSACTION
-- +goose Up

-- User access hashes seen by a user's update manager (gotd
-- updates.UserAccessHasher); without them gotd falls back to memory.
-- target_user_id is the user the hash belongs to.
CREATE TABLE telegram_user_access_hashes (
    user_id        BIGINT      NOT NULL,
    target_user_id BIGINT      NOT NULL,
    access_hash    BIGINT      NOT NULL,
    updated_at     DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    PRIMARY KEY (user_id, target_user_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;
