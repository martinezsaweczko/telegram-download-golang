-- +goose NO TRANSACTION
-- +goose Up

-- Channel access hashes per user (gotd updates.ChannelAccessHasher). This is
-- the only place channel access hashes are stored. They outlive a reset of
-- the update state, so there is no foreign key.
CREATE TABLE telegram_channel_access_hashes (
    user_id     BIGINT      NOT NULL,
    channel_id  BIGINT      NOT NULL,
    access_hash BIGINT      NOT NULL,
    updated_at  DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    PRIMARY KEY (user_id, channel_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;
