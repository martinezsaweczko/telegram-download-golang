-- +goose NO TRANSACTION
-- +goose Up

-- Channel pts per user. Rows exist only while the user has a common state:
-- the foreign key makes SetChannelPts fail without one, and SetState deletes
-- them (gotd forgets channel pts when the common state is reset).
CREATE TABLE telegram_channel_state (
    user_id    BIGINT      NOT NULL,
    channel_id BIGINT      NOT NULL,
    pts        INT         NOT NULL,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    PRIMARY KEY (user_id, channel_id),
    CONSTRAINT fk_telegram_channel_state_user
        FOREIGN KEY (user_id) REFERENCES telegram_update_state (user_id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;
