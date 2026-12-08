-- +goose NO TRANSACTION
-- +goose Up

-- live_message_id: the newest message ID the live watch has seen in the
-- channel, NULL until it sees one. A new message further ahead means the
-- update stream missed the ones between, and the bound of a gap backfill.
ALTER TABLE channels
    ADD COLUMN live_message_id BIGINT NULL AFTER backfill_cursor_message_id,
    ADD CONSTRAINT chk_channels_live_message_id CHECK (live_message_id IS NULL OR live_message_id > 0);
